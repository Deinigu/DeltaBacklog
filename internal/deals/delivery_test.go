package deals

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// flaky fails its first `fails` sends with err, then delivers.
type flaky struct {
	mu    sync.Mutex
	fails int
	err   error
	calls int
	sent  []string
}

func (f *flaky) Send(_ context.Context, text, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fails < 0 || f.calls <= f.fails {
		return f.err
	}
	f.sent = append(f.sent, text)
	return nil
}

func noRetryWait(t *testing.T) {
	t.Helper()
	old := DeliveryRetryDelay
	DeliveryRetryDelay = 0
	t.Cleanup(func() { DeliveryRetryDelay = old })
}

func TestTelegramTemporaryErrors(t *testing.T) {
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, `{"ok":false,"description":"some reason"}`)
	}))
	tg, _ := NewTelegram(testToken, testChat)
	tg.base = srv.URL
	for _, c := range []struct {
		status    int
		temporary bool
	}{{429, true}, {500, true}, {502, true}, {503, true}, {400, false}, {401, false}, {403, false}, {404, false}} {
		status = c.status
		err := tg.Send(context.Background(), "x", "")
		if err == nil || IsTemporary(err) != c.temporary || !strings.Contains(err.Error(), "some reason") {
			t.Errorf("HTTP %d: %v (temporary %v)", c.status, err, IsTemporary(err))
		}
	}
	srv.Close()
	if err := tg.Send(context.Background(), "x", ""); !IsTemporary(err) || err.Error() != "Telegram could not be reached" {
		t.Errorf("unreachable: %v", err)
	}
}

func TestShortTelegramOutageIsRetriedInTheSameRun(t *testing.T) {
	noRetryWait(t)
	d, src := alertDB(t)
	setPrice(src, "g1", cur(500, 1500, 66), 500)
	setPrice(src, "g2", cur(500, 1500, 66), 500)
	f := &flaky{fails: 2, err: &TemporaryError{"Telegram could not be reached"}} // both messages fail once
	res, err := Check(context.Background(), d, src, f)
	if err != nil || !res.Sent || len(f.sent) != 2 || f.calls != 4 {
		t.Fatalf("%v %+v sent %q after %d calls", err, res, f.sent, f.calls)
	}
	var n int
	d.QueryRow(`SELECT count(*) FROM deal_alert WHERE pending = 1`).Scan(&n)
	if n != 0 {
		t.Errorf("%d alerts still pending", n)
	}
}

func TestTelegramOutageKeepsItsStartAndEnds(t *testing.T) {
	noRetryWait(t)
	d, src := alertDB(t)
	setPrice(src, "g1", cur(500, 1500, 66), 500)
	ctx := context.Background()
	down := &flaky{fails: -1, err: &TemporaryError{"Telegram did not answer within 10 s"}}
	_, err := Check(ctx, d, src, down)
	var ue *UndeliveredError
	if !errors.As(err, &ue) || !ue.Temporary || ue.Since.IsZero() || !strings.Contains(err.Error(), "tried again at the next check: Telegram did not answer") {
		t.Fatalf("first failure: %v", err)
	}
	if down.calls != 2 {
		t.Errorf("one send and one retry, got %d calls", down.calls)
	}
	// Pretend the outage began a day ago: a later failed check keeps that start.
	old := time.Now().Add(-25 * time.Hour).UTC().Format(timeFmt)
	d.Exec(`UPDATE setting SET value = ? WHERE key = 'deals_undelivered_since'`, old)
	_, err = Check(ctx, d, src, down)
	if !errors.As(err, &ue) || time.Since(ue.Since) < 24*time.Hour {
		t.Fatalf("the streak's start was lost: %v %+v", err, ue)
	}
	// Telegram is back: the pending alert goes out and the streak ends.
	up := &flaky{}
	if _, err := Check(ctx, d, src, up); err != nil || len(up.sent) != 1 {
		t.Fatalf("recovery: %v %q", err, up.sent)
	}
	var n int
	d.QueryRow(`SELECT count(*) FROM setting WHERE key = 'deals_undelivered_since'`).Scan(&n)
	if n != 0 {
		t.Error("the streak is still recorded after a delivery")
	}
}

func TestSetupErrorIsNotTemporaryAndNotRetried(t *testing.T) {
	noRetryWait(t)
	d, src := alertDB(t)
	setPrice(src, "g1", cur(500, 1500, 66), 500)
	bad := &flaky{fails: -1, err: errors.New("Telegram answered HTTP 400: Bad Request: chat not found")}
	_, err := Check(context.Background(), d, src, bad)
	var ue *UndeliveredError
	if !errors.As(err, &ue) || ue.Temporary || bad.calls != 1 {
		t.Fatalf("%v %+v after %d calls", err, ue, bad.calls)
	}
}

func TestRetryWaitStopsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if sleepCtx(ctx, time.Hour) || time.Since(start) > time.Second {
		t.Error("the wait ignored the cancelled context")
	}
	if !sleepCtx(context.Background(), 0) {
		t.Error("a zero wait must run to its end")
	}
}
