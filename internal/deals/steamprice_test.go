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

// failingSteam is a source whose Steam call fails (a rate limit, say).
type failingSteam struct{ *steamSource }

func (f *failingSteam) SteamOffers(context.Context, []string, string) (map[string]Current, error) {
	return nil, &RateLimitError{}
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
	rep, err := Refresh(context.Background(), d, &failingSteam{ok}, Options{})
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
	if err := RefreshOne(context.Background(), d, &failingSteam{ok}, 1); err != nil {
		t.Errorf("RefreshOne must not fail on Steam: %v", err)
	}
}

func TestSteamPriceOnlyInTheRowCurrency(t *testing.T) {
	usd := steamPrices{offers: map[string]Current{"a": {Shop: "Steam", Price: Money{1999, "USD"}}}}
	if o := withSteam(Overview{}, usd, "a"); o.Steam != nil {
		t.Error("no current, no low: the row is in EUR, a USD Steam price is left out")
	}
	if o := withSteam(Overview{Low: &Low{Price: Money{500, "USD"}}}, usd, "a"); o.Steam == nil {
		t.Error("the low is in USD: the Steam price fits")
	}
	if o := withSteam(Overview{}, steamPrices{Err: errors.New("down")}, "a"); !o.KeepSteam || o.Steam != nil {
		t.Errorf("failed read: %+v", o)
	}
}
