package deals

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestClientLeavesOutTheExcludedStores(t *testing.T) {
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
	ctx := Scoped(context.Background(), StorePrefs{Excluded: []string{"epic game store", "Microsoft Store", "Not A Shop"}})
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
	ctx = Scoped(context.Background(), StorePrefs{Excluded: []string{"Steam", "GOG", "Epic Game Store", "Microsoft Store"}})
	if err := call(ctx); !errors.Is(err, ErrNoShopLeft) || len(seen) != 0 {
		t.Errorf("unknown stores: %v, calls %v", err, seen)
	}
	// A ranking alone puts nothing in the context.
	if ExcludedShops(Scoped(context.Background(), StorePrefs{Shops: []string{"Steam"}})) != nil {
		t.Error("a plain ranking must not limit the shops")
	}
}

// scopeSpy records which shops each price call was limited to ("" = all).
type scopeSpy struct {
	*shopSource
	calls []string
}

func (s *scopeSpy) note(ctx context.Context, what string) {
	s.calls = append(s.calls, what+"="+strings.Join(ExcludedShops(ctx), "+"))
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

func TestExcludedStoresReachEveryPriceCall(t *testing.T) {
	d, h := alertDB(t)
	spy := &scopeSpy{shopSource: &shopSource{histSource: h, offers: map[string][]Current{}}}
	setPrice(h, "g1", cur(900, 1500, 40), 500) // on sale above its low: the two-year low is read
	spy.offers["g1"] = []Current{saleAt("Steam", 900, 1500, 40)}
	if err := SaveStorePrefs(d, StorePrefs{Shops: []string{"Steam"}, Threshold: 15, Excluded: []string{"Epic Game Store", "Microsoft Store"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := Check(context.Background(), d, spy, nil); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(spy.calls, " ")
	for _, want := range []string{"overview=Epic Game Store+Microsoft Store", "offers=Epic Game Store+Microsoft Store", "history=Epic Game Store+Microsoft Store"} {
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
	if last := spy.calls[len(spy.calls)-1]; last != "overview=Epic Game Store+Microsoft Store" {
		t.Errorf("RefreshOne: %s", last)
	}
	// Ticking them again: the calls ask every shop.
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

func TestExcludedSettingAndStaleLows(t *testing.T) {
	d, h := alertDB(t)
	for name, p := range map[string]StorePrefs{
		"markup": {Threshold: 15, Excluded: []string{"<b>"}},
		"twice":  {Threshold: 15, Excluded: []string{"Epic Game Store", "EPIC GAME STORE"}},
		"many":   {Threshold: 15, Excluded: make([]string, MaxExcluded+1)},
	} {
		if p.Validate() == nil {
			t.Errorf("%s must be refused", name)
		}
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
		{StorePrefs{Shops: []string{"Steam"}, Threshold: 15}, false},                                                         // a ranking: every shop still counts
		{StorePrefs{Threshold: 15, Excluded: []string{"Epic Game Store", "Microsoft Store"}}, true},                          // two left out
		{StorePrefs{Shops: []string{"GOG"}, Threshold: 30, Excluded: []string{"microsoft store", "Epic Game Store"}}, false}, // same two
		{StorePrefs{Threshold: 30, Excluded: []string{"Epic Game Store"}}, true},                                             // one back
		{StorePrefs{Threshold: 30}, true}, // every shop again
	}
	for i, s := range steps {
		d.Exec(`UPDATE deal_price SET low2y_price = 100, low2y_checked_at = '2026-01-01T00:00:00Z'`)
		if err := SaveStorePrefs(d, s.p); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if got := LoadStorePrefs(d); len(got.Excluded) != len(s.p.Excluded) || got.Threshold != s.p.Threshold {
			t.Errorf("step %d: loaded %+v", i, got)
		}
		if reset := low2y() == 0; reset != s.reset {
			t.Errorf("step %d: two-year lows reset = %v, want %v", i, reset, s.reset)
		}
	}
}
