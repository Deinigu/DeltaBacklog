package deals

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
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
