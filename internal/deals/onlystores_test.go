package deals

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestClientAsksOnlyTheListedStores(t *testing.T) {
	seen := map[string]string{} // path -> shops parameter
	c := fakeITAD(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/service/shops/v1":
			w.Write([]byte(`[{"id":61,"title":"Steam"},{"id":35,"title":"GOG"},{"id":16,"title":"Epic Game Store"},{"id":48,"title":"Microsoft Store"}]`))
			return
		case "/games/overview/v2":
			w.Write([]byte(`{"prices":[]}`))
		case "/games/prices/v3":
			w.Write([]byte(`[]`))
		case "/games/history/v2":
			w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected %s", r.URL)
		}
		seen[r.URL.Path] = r.URL.Query().Get("shops")
	})
	call := func(ctx context.Context) error {
		if _, err := c.Overview(ctx, []string{"a"}, "ES"); err != nil {
			return err
		}
		if _, err := c.Offers(ctx, []string{"a"}, "ES"); err != nil {
			return err
		}
		_, _, err := c.LowSince(ctx, "a", "ES", time.Now().Add(-HistoryWindow))
		return err
	}
	if err := call(context.Background()); err != nil {
		t.Fatal(err)
	}
	for p, s := range seen {
		if s != "" {
			t.Errorf("unscoped %s asked for shops %q", p, s)
		}
	}
	ctx := Scoped(context.Background(), StorePrefs{Shops: []string{"steam", "GOG", "Not A Shop"}, Only: true})
	if err := call(ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/games/overview/v2", "/games/prices/v3", "/games/history/v2"} {
		if seen[p] != "35,61" {
			t.Errorf("%s: shops = %q, want 35,61", p, seen[p])
		}
	}
	// None of the listed stores known: an error, never a call for every shop.
	clear(seen)
	ctx = Scoped(context.Background(), StorePrefs{Shops: []string{"Nowhere"}, Only: true})
	if err := call(ctx); !errors.Is(err, ErrNoListedShop) || len(seen) != 0 {
		t.Errorf("unknown stores: %v, calls %v", err, seen)
	}
	// A ranking without Only puts nothing in the context.
	if ScopedShops(Scoped(context.Background(), StorePrefs{Shops: []string{"Steam"}})) != nil {
		t.Error("a plain ranking must not limit the shops")
	}
}

// scopeSpy records which shops each price call was limited to ("" = all).
type scopeSpy struct {
	*shopSource
	calls []string
}

func (s *scopeSpy) note(ctx context.Context, what string) {
	s.calls = append(s.calls, what+"="+strings.Join(ScopedShops(ctx), "+"))
}

func (s *scopeSpy) Overview(ctx context.Context, ids []string, country string) (map[string]Overview, error) {
	s.note(ctx, "overview")
	return s.shopSource.Overview(ctx, ids, country)
}

func (s *scopeSpy) Offers(ctx context.Context, ids []string, country string) (map[string][]Current, error) {
	s.note(ctx, "offers")
	return s.shopSource.Offers(ctx, ids, country)
}

func (s *scopeSpy) LowSince(ctx context.Context, id, country string, since time.Time) (Money, bool, error) {
	s.note(ctx, "history")
	return s.shopSource.LowSince(ctx, id, country, since)
}

func TestOnlyListedStoresReachEveryPriceCall(t *testing.T) {
	d, h := alertDB(t)
	spy := &scopeSpy{shopSource: &shopSource{histSource: h, offers: map[string][]Current{}}}
	setPrice(h, "g1", cur(900, 1500, 40), 500) // on sale above its low: the two-year low is read
	spy.offers["g1"] = []Current{saleAt("Steam", 900, 1500, 40)}
	if err := SaveStorePrefs(d, StorePrefs{Shops: []string{"Steam", "GOG"}, Threshold: 15, Only: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := Check(context.Background(), d, spy, nil); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(spy.calls, " ")
	for _, want := range []string{"overview=Steam+GOG", "offers=Steam+GOG", "history=Steam+GOG"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	for _, c := range spy.calls {
		if strings.HasSuffix(c, "=") {
			t.Errorf("unscoped call %s in %s", c, got)
		}
	}
	if err := RefreshOne(context.Background(), d, spy, 1); err != nil {
		t.Fatal(err)
	}
	if last := spy.calls[len(spy.calls)-1]; last != "overview=Steam+GOG" {
		t.Errorf("RefreshOne: %s", last)
	}
	// Turning Only off: the calls ask every shop again.
	spy.calls = nil
	if err := SaveStorePrefs(d, StorePrefs{Shops: []string{"Steam", "GOG"}, Threshold: 15}); err != nil {
		t.Fatal(err)
	}
	if _, err := Refresh(context.Background(), d, spy, Options{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range spy.calls {
		if !strings.HasSuffix(c, "=") {
			t.Errorf("still scoped: %v", spy.calls)
		}
	}
}

func TestStoreOnlySettingAndStaleLows(t *testing.T) {
	d, h := alertDB(t)
	if err := (StorePrefs{Only: true, Threshold: 15}).Validate(); err == nil {
		t.Error("only with no store listed must be refused")
	}
	setPrice(h, "g1", cur(900, 1500, 40), 500)
	if _, err := Refresh(context.Background(), d, h, Options{}); err != nil {
		t.Fatal(err)
	}
	d.Exec(`UPDATE deal_price SET low2y_price = 100, low2y_checked_at = '2026-01-01T00:00:00Z'`)
	low2y := func() (n int) {
		d.QueryRow(`SELECT count(*) FROM deal_price WHERE low2y_checked_at IS NOT NULL`).Scan(&n)
		return
	}
	if low2y() == 0 {
		t.Fatal("could not seed a price row")
	}
	steps := []struct {
		p     StorePrefs
		reset bool
	}{
		{StorePrefs{Shops: []string{"Steam"}, Threshold: 15}, false},                    // a ranking: every shop still counts
		{StorePrefs{Shops: []string{"Steam", "GOG"}, Threshold: 15, Only: true}, true},  // only these now
		{StorePrefs{Shops: []string{"GOG", "steam"}, Threshold: 30, Only: true}, false}, // same shops, other order
		{StorePrefs{Shops: []string{"Steam"}, Threshold: 30, Only: true}, true},         // fewer shops
		{StorePrefs{Threshold: 30}, true},                                               // every shop again
	}
	for i, s := range steps {
		d.Exec(`UPDATE deal_price SET low2y_price = 100, low2y_checked_at = '2026-01-01T00:00:00Z'`)
		if err := SaveStorePrefs(d, s.p); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if got := LoadStorePrefs(d); got.Only != s.p.Only || got.Threshold != s.p.Threshold {
			t.Errorf("step %d: loaded %+v", i, got)
		}
		if reset := low2y() == 0; reset != s.reset {
			t.Errorf("step %d: two-year lows reset = %v, want %v", i, reset, s.reset)
		}
	}
}
