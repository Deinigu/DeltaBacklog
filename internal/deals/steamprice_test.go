package deals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestClientSteamOffersIgnoreTheExcludedStores(t *testing.T) {
	var shops string
	c := fakeITAD(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/games/prices/v3" {
			t.Errorf("unexpected %s", r.URL) // no shop list read: Steam's id is fixed
			return
		}
		shops = r.URL.Query().Get("shops")
		w.Write([]byte(`[{"id":"a","deals":[{"shop":{"id":61,"name":"Steam"},"price":{"amountInt":1799,"currency":"EUR"},"regular":{"amountInt":5999,"currency":"EUR"},"cut":70}]},
			{"id":"b","deals":[]}]`))
	})
	ctx := Scoped(context.Background(), StorePrefs{Excluded: []string{"Steam"}})
	got, err := c.SteamOffers(ctx, []string{"a", "b"}, "ES")
	if err != nil || shops != "61" {
		t.Fatalf("%v, shops=%q", err, shops)
	}
	if a, ok := got["a"]; !ok || a.Price.Cents != 1799 || a.Cut != 70 {
		t.Errorf("a = %+v", got["a"])
	}
	if _, ok := got["b"]; ok {
		t.Error("b is not sold on Steam")
	}
}

// steamSource adds Steam's offers to the fake ITAD with per-shop offers.
type steamSource struct {
	*shopSource
	steam      map[string]Current
	steamCalls int
}

func (s *steamSource) SteamOffers(_ context.Context, ids []string, _ string) (map[string]Current, error) {
	s.steamCalls++
	out := map[string]Current{}
	for _, id := range ids {
		if o, ok := s.steam[id]; ok {
			out[id] = o
		}
	}
	return out, nil
}

func TestSteamPriceIsStoredNextToTheShownPrice(t *testing.T) {
	d, h := alertDB(t)
	src := &steamSource{shopSource: &shopSource{histSource: h, offers: map[string][]Current{}}, steam: map[string]Current{}}
	gog := saleAt("GOG", 900, 1500, 40)
	setPrice(h, "g1", &gog, 500)
	src.steam["g1"] = saleAt("Steam", 1200, 1500, 20)
	setPrice(h, "g2", cur(700, 1000, 30), 500) // not on Steam
	src.steam["g3"] = Current{Shop: "Steam", Price: Money{1000, "USD"}}
	setPrice(h, "g3", cur(800, 1000, 20), 500) // another currency: left out
	if _, err := Check(context.Background(), d, src, nil); err != nil {
		t.Fatal(err)
	}
	if src.steamCalls != 1 {
		t.Errorf("one batched Steam call, got %d", src.steamCalls)
	}
	steam := func(id int) (p sql.NullInt64, c sql.NullInt64) {
		d.QueryRow(`SELECT steam_price, steam_cut FROM deal_price WHERE game_id = ?`, id).Scan(&p, &c)
		return
	}
	if p, c := steam(1); p.Int64 != 1200 || c.Int64 != 20 {
		t.Errorf("g1: %v %v", p, c)
	}
	if p, _ := steam(2); p.Valid {
		t.Errorf("g2 is not on Steam: %v", p)
	}
	if p, _ := steam(3); p.Valid {
		t.Errorf("g3 in another currency: %v", p)
	}
	l, err := Load(d, true)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(l.Prices[0])
	var out map[string]any
	json.Unmarshal(b, &out)
	if out["steam_price"] != float64(1200) || out["steam_cut"] != float64(20) || *l.Prices[0].Shop != "GOG" {
		t.Errorf("json %s", b)
	}
	// Steam stops selling it: the next refresh clears the column.
	delete(src.steam, "g1")
	if err := RefreshOne(context.Background(), d, src, 1); err != nil {
		t.Fatal(err)
	}
	if p, _ := steam(1); p.Valid {
		t.Errorf("g1 still has a Steam price: %v", p)
	}
}

func TestWishlistHasTheSteamPrice(t *testing.T) {
	d := newDB(t)
	h := wishSource()
	src := &steamSource{shopSource: &shopSource{histSource: h, offers: map[string][]Current{}}, steam: map[string]Current{"w10": saleAt("Steam", 1499, 1499, 0)}}
	if _, err := CheckWith(context.Background(), d, src, &fakeWish{entries: entries(10, 20)}, nil); err != nil {
		t.Fatal(err)
	}
	var p sql.NullInt64
	d.QueryRow(`SELECT steam_price FROM wish_price WHERE appid = 10`).Scan(&p)
	if p.Int64 != 1499 {
		t.Errorf("wishlist steam price %v", p)
	}
}

// failingSteam is a source whose Steam call fails with err.
type failingSteam struct {
	*steamSource
	err   error
	calls int
}

func (f *failingSteam) SteamOffers(context.Context, []string, string) (map[string]Current, error) {
	f.calls++
	return nil, f.err
}

func TestAFailedSteamCallKeepsTheOldSteamPriceAndPricesTheRest(t *testing.T) {
	d, h := alertDB(t)
	ok := &steamSource{shopSource: &shopSource{histSource: h, offers: map[string][]Current{}}, steam: map[string]Current{"g1": saleAt("Steam", 1200, 1500, 20)}}
	gog := saleAt("GOG", 900, 1500, 40)
	setPrice(h, "g1", &gog, 500)
	if _, err := Refresh(context.Background(), d, ok, Options{}); err != nil {
		t.Fatal(err)
	}
	cheaper := saleAt("GOG", 800, 1500, 46)
	setPrice(h, "g1", &cheaper, 500)
	down := &failingSteam{steamSource: ok, err: errors.New("IsThereAnyDeal answered 502 Bad Gateway")}
	rep, err := Refresh(context.Background(), d, down, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var price, steam sql.NullInt64
	d.QueryRow(`SELECT cur_price, steam_price FROM deal_price WHERE game_id = 1`).Scan(&price, &steam)
	if price.Int64 != 800 || steam.Int64 != 1200 {
		t.Errorf("price %v (want 800, refreshed), steam %v (want 1200, kept)", price, steam)
	}
	if rep.SteamNote == "" || !strings.Contains(rep.String(), "Steam prices not updated") {
		t.Errorf("report %q", rep.String())
	}
	// After a match fix the old Steam price may be another game's: RefreshOne clears it rather than keep it.
	if err := RefreshOne(context.Background(), d, down, 1); err != nil {
		t.Errorf("RefreshOne must not fail on Steam: %v", err)
	}
	d.QueryRow(`SELECT steam_price FROM deal_price WHERE game_id = 1`).Scan(&steam)
	if steam.Valid {
		t.Errorf("RefreshOne kept %v", steam)
	}
	// A rate limit on Steam costs nothing else: the library prices are saved, the wishlist is still priced, only the
	// wishlist's own Steam call is skipped.
	setPrice(h, "g1", &gog, 500)
	h.byApp = map[int64]Game{10: {ID: "w10", Slug: "hollow-knight", Title: "Hollow Knight"}}
	h.prices["w10"] = Overview{Current: cur(500, 1500, 66)}
	limited := &failingSteam{steamSource: ok, err: &RateLimitError{}}
	rep, err = Refresh(context.Background(), d, limited, Options{Wishlist: &fakeWish{entries: entries(10)}})
	d.QueryRow(`SELECT cur_price FROM deal_price WHERE game_id = 1`).Scan(&price)
	if err != nil || rep.Stopped != "" || price.Int64 != 900 || rep.WishPriced != 1 || rep.SteamNote == "" || limited.calls != 1 {
		t.Errorf("rate limit: %v, stopped %q, price %v, wishlist priced %d, note %q, steam calls %d", err, rep.Stopped, price, rep.WishPriced, rep.SteamNote, limited.calls)
	}
}

func TestAKeptSteamPriceIsDroppedWhenTheCurrencyChanges(t *testing.T) {
	d, h := alertDB(t)
	ok := &steamSource{shopSource: &shopSource{histSource: h, offers: map[string][]Current{}}, steam: map[string]Current{"g1": saleAt("Steam", 1200, 1500, 20)}}
	gog := saleAt("GOG", 900, 1500, 40)
	setPrice(h, "g1", &gog, 500)
	if _, err := Refresh(context.Background(), d, ok, Options{}); err != nil {
		t.Fatal(err)
	}
	h.prices["g1"] = Overview{Low: &Low{Shop: "GOG", Price: Money{500, "USD"}, At: "2024-01-01T00:00:00Z"}}
	if _, err := Refresh(context.Background(), d, &failingSteam{steamSource: ok, err: errors.New("502")}, Options{}); err != nil {
		t.Fatal(err)
	}
	var currency string
	var steam sql.NullInt64
	d.QueryRow(`SELECT currency, steam_price FROM deal_price WHERE game_id = 1`).Scan(&currency, &steam)
	if currency != "USD" || steam.Valid {
		t.Errorf("currency %s, steam %v: a EUR Steam price must not stay on a USD row", currency, steam)
	}
}

func TestSteamPriceOnlyInTheRowCurrency(t *testing.T) {
	d, h := alertDB(t)
	src := &steamSource{shopSource: &shopSource{histSource: h, offers: map[string][]Current{}}, steam: map[string]Current{
		"g1": {Shop: "Steam", Price: Money{1999, "USD"}, Cut: 10}, // no other price, no low: the row takes USD
		"g2": {Shop: "Steam", Price: Money{1999, "USD"}},          // the row is in EUR: left out
	}}
	h.prices["g1"] = Overview{}
	setPrice(h, "g2", cur(700, 1000, 30), 500)
	if _, err := Refresh(context.Background(), d, src, Options{}); err != nil {
		t.Fatal(err)
	}
	row := func(id int) (currency string, steam sql.NullInt64) {
		d.QueryRow(`SELECT currency, steam_price FROM deal_price WHERE game_id = ?`, id).Scan(&currency, &steam)
		return
	}
	if c, p := row(1); c != "USD" || p.Int64 != 1999 {
		t.Errorf("g1: %s %v", c, p)
	}
	if c, p := row(2); c != "EUR" || p.Valid {
		t.Errorf("g2: %s %v", c, p)
	}
}

func TestOnlyTheFailedSteamBatchKeepsItsOldPrice(t *testing.T) {
	d, _ := alertDB(t)
	for _, q := range []string{
		`INSERT INTO deal_match(game_id, itad_id, itad_title, itad_slug, source) VALUES (1, 'a', 'A', '', 'title'), (2, 'b', 'B', '', 'title'), (3, 'c', 'C', '', 'title')`,
		`INSERT INTO deal_price(game_id, currency, cur_price, fetched_at, steam_price) VALUES (1, 'EUR', 100, 'x', 1), (2, 'EUR', 100, 'x', 2), (3, 'EUR', 100, 'x', 3)`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	part := steamPrices{offers: map[string]Current{"a": {Shop: "Steam", Price: Money{999, "EUR"}}}, read: map[string]bool{"a": true, "b": true}, Err: errors.New("down")}
	if err := saveSteam(d, libSteam, part, map[string][]int64{"a": {1}, "b": {2}, "c": {3}}, "ES"); err != nil {
		t.Fatal(err)
	}
	// Prices read for another country (the owner switched mid-run) are not written.
	other := steamPrices{offers: map[string]Current{"c": {Shop: "Steam", Price: Money{5, "EUR"}}}, read: map[string]bool{"c": true}}
	if err := saveSteam(d, libSteam, other, map[string][]int64{"c": {3}}, "DE"); err != nil {
		t.Fatal(err)
	}
	want := map[int]sql.NullInt64{1: {Int64: 999, Valid: true}, 2: {}, 3: {Int64: 3, Valid: true}}
	for id, w := range want {
		var p sql.NullInt64
		d.QueryRow(`SELECT steam_price FROM deal_price WHERE game_id = ?`, id).Scan(&p)
		if p != w {
			t.Errorf("game %d: %v, want %v", id, p, w)
		}
	}
}
