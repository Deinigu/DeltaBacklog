package deals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// Preferred stores: the owner ranks shops (Steam over Epic, say). The price kept for a game is the offer of the
// highest-ranked shop that sells it, not the cheapest one; a clearly cheaper offer elsewhere is kept as a hint (alt).
// An empty list means the cheapest offer, as before. Separately, the owner can untick shops (Excluded): those are left out
// altogether, so their prices, lows and alerts never show (an Epic or Microsoft Store sale, say). Every shop counts by
// default, also one ITAD adds later.

const (
	settingStores    = "deals_stores"
	settingThreshold = "deals_store_threshold"
	settingExcluded  = "deals_store_excluded"

	// DefaultThreshold is how much cheaper (percent) another shop must be to be shown as a hint.
	DefaultThreshold = 15
	// MaxStores is the longest ranking.
	MaxStores = 30
	// MaxExcluded is the most shops that can be unticked (ITAD tracks about 50 per country).
	MaxExcluded  = 200
	maxStoreName = 60
)

// StorePrefs is the ranking (Shops in order of preference, Threshold in percent) and the shops left out (Excluded, see
// Scoped).
type StorePrefs struct {
	Shops     []string `json:"stores"`
	Threshold int      `json:"threshold"`
	Excluded  []string `json:"excluded"`
}

// Limited reports whether some shops are left out.
func (p StorePrefs) Limited() bool { return len(p.Excluded) > 0 }

// Active reports whether a ranking is set (otherwise prices are the cheapest offer, as ever).
func (p StorePrefs) Active() bool { return len(p.Shops) > 0 }

// ValidShopName: a plain shop name, as ITAD writes them ("Steam", "Humble Store", "GOG"). No markup or control characters.
func ValidShopName(s string) bool {
	if s != strings.TrimSpace(s) || s == "" || len([]rune(s)) > maxStoreName {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || strings.ContainsRune("<>\"`\\", r) {
			return false
		}
	}
	return true
}

// Validate checks a ranking from the API: at most MaxStores valid, distinct names (case aside) and a threshold of 0 to 100.
func (p StorePrefs) Validate() error {
	if len(p.Shops) > MaxStores {
		return fmt.Errorf("at most %d stores", MaxStores)
	}
	seen := map[string]bool{}
	for _, s := range p.Shops {
		if !ValidShopName(s) {
			return errors.New("invalid store name")
		}
		k := strings.ToLower(s)
		if seen[k] {
			return fmt.Errorf("%s is listed twice", s)
		}
		seen[k] = true
	}
	if p.Threshold < 0 || p.Threshold > 100 {
		return errors.New("threshold must be between 0 and 100")
	}
	if len(p.Excluded) > MaxExcluded {
		return fmt.Errorf("at most %d stores can be left out", MaxExcluded)
	}
	out := map[string]bool{}
	for _, s := range p.Excluded {
		if !ValidShopName(s) {
			return errors.New("invalid store name")
		}
		if out[strings.ToLower(s)] {
			return fmt.Errorf("%s is left out twice", s)
		}
		out[strings.ToLower(s)] = true
	}
	return nil
}

// LoadStorePrefs reads the ranking; a missing or damaged setting means no ranking and the default threshold.
func LoadStorePrefs(d *sql.DB) StorePrefs {
	p := StorePrefs{Shops: []string{}, Threshold: DefaultThreshold, Excluded: []string{}}
	var shops []string
	if json.Unmarshal([]byte(settingValue(d, settingStores)), &shops) == nil && shops != nil {
		p.Shops = shops
	}
	if v := settingValue(d, settingThreshold); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n >= 0 && n <= 100 {
			p.Threshold = n
		}
	}
	var ex []string
	if json.Unmarshal([]byte(settingValue(d, settingExcluded)), &ex) == nil && ex != nil {
		p.Excluded = ex
	}
	if p.Validate() != nil {
		return StorePrefs{Shops: []string{}, Threshold: DefaultThreshold, Excluded: []string{}}
	}
	return p
}

// SaveStorePrefs validates and stores the ranking. Cached prices stay as they are until the next refresh.
func SaveStorePrefs(d *sql.DB, p StorePrefs) error {
	if p.Shops == nil {
		p.Shops = []string{}
	}
	if p.Excluded == nil {
		p.Excluded = []string{}
	}
	if err := p.Validate(); err != nil {
		return err
	}
	b, _ := json.Marshal(p.Shops)
	old := LoadStorePrefs(d)
	ex, _ := json.Marshal(p.Excluded)
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range map[string]string{settingStores: string(b), settingThreshold: fmt.Sprint(p.Threshold), settingExcluded: string(ex)} {
		if _, err := tx.Exec(`INSERT INTO setting(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, k, v); err != nil {
			return err
		}
	}
	if scopeKey(old) != scopeKey(p) { // other shops count now: the two-year lows read from their history are stale
		for _, t := range []string{"deal_price", "wish_price"} {
			if _, err := tx.Exec(`UPDATE ` + t + ` SET low2y_price = NULL, low2y_checked_at = NULL`); err != nil {
				return err
			}
		}
	}
	if len(p.Shops) == 0 { // no ranking: the hints of the old one are stale
		for _, t := range []string{"deal_price", "wish_price"} {
			if _, err := tx.Exec(`UPDATE ` + t + ` SET alt_shop = NULL, alt_price = NULL, alt_url = NULL WHERE alt_shop IS NOT NULL`); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Choose applies the ranking to the offers of one game. chosen is the offer of the highest-ranked listed shop that has
// one; shops not listed rank below all listed ones, and among those (or when no listed shop sells it) the cheapest wins.
// alt is the cheapest offer overall when it is at another shop and more than Threshold percent cheaper than chosen.
func Choose(offers []Current, p StorePrefs) (chosen, alt *Current) {
	rank := map[string]int{}
	for i, s := range p.Shops {
		if _, ok := rank[strings.ToLower(s)]; !ok {
			rank[strings.ToLower(s)] = i
		}
	}
	rankOf := func(o *Current) int {
		if r, ok := rank[strings.ToLower(o.Shop)]; ok {
			return r
		}
		return len(p.Shops)
	}
	var best, cheapest *Current
	for i := range offers {
		o := &offers[i]
		if o.Price.Currency == "" {
			continue
		}
		if best == nil || rankOf(o) < rankOf(best) || (rankOf(o) == rankOf(best) && o.Price.Cents < best.Price.Cents) {
			best = o
		}
		if cheapest == nil || o.Price.Cents < cheapest.Price.Cents || (o.Price.Cents == cheapest.Price.Cents && rankOf(o) < rankOf(cheapest)) {
			cheapest = o
		}
	}
	if best == nil {
		return nil, nil
	}
	c := *best
	if cheapest.Price.Currency == c.Price.Currency && !strings.EqualFold(cheapest.Shop, c.Shop) && cheapest.Price.Cents < c.Price.Cents &&
		(c.Price.Cents-cheapest.Price.Cents)*100 > int64(p.Threshold)*c.Price.Cents {
		a := *cheapest
		return &c, &a
	}
	return &c, nil
}

// scopeKey names the shops left out ("" = none), to tell when that changed.
func scopeKey(p StorePrefs) string {
	k := make([]string, len(p.Excluded))
	for i, s := range p.Excluded {
		k[i] = strings.ToLower(s)
	}
	sort.Strings(k)
	return strings.Join(k, "\n")
}

type shopsKey struct{}

// Scoped returns ctx carrying the shops the owner left out (otherwise ctx as it is). The Client reads it and asks ITAD for
// every other shop, so the current price, the all-time low, the per-shop offers and the price history all leave them out.
func Scoped(ctx context.Context, p StorePrefs) context.Context {
	if !p.Limited() {
		return ctx
	}
	return context.WithValue(ctx, shopsKey{}, append([]string(nil), p.Excluded...))
}

// ExcludedShops is the list Scoped put in ctx (nil = no shop left out).
func ExcludedShops(ctx context.Context) []string {
	s, _ := ctx.Value(shopsKey{}).([]string)
	return s
}

// ShopSource is the optional per-shop price lookup (the real Client has it): every shop's current offer for many games in
// one request. Refreshes use it only when a ranking is set.
type ShopSource interface {
	// Offers reads the current offers of up to MaxOffersBatch games for a country, keyed by ITAD game id.
	Offers(ctx context.Context, ids []string, country string) (map[string][]Current, error)
}

// ShopLister is the optional list of shop names (for the Stores sheet).
type ShopLister interface {
	Shops(ctx context.Context, country string) ([]string, error)
}

// MaxOffersBatch is how many games one Offers call asks for.
const MaxOffersBatch = 200

// loadOffers reads the per-shop offers of all ids, 200 games per request. It returns nil (and calls nothing) when no
// ranking is set or the source cannot list offers: prices are then the overview's cheapest offer, as before.
func loadOffers(ctx context.Context, src Source, ids []string, country string, p StorePrefs) (map[string][]Current, error) {
	ss, ok := src.(ShopSource)
	if !ok || !p.Active() || len(ids) == 0 {
		return nil, nil
	}
	out := map[string][]Current{}
	for rest := ids; len(rest) > 0; {
		n := min(len(rest), MaxOffersBatch)
		got, err := ss.Offers(ctx, rest[:n], country)
		if err != nil {
			return nil, err
		}
		for k, v := range got {
			out[k] = v
		}
		rest = rest[n:]
	}
	return out, nil
}

// SteamSource is the optional Steam price lookup (the real Client has it): Steam's current offer for many games in one
// request, read at every refresh to show next to the price, whatever the ranking or the stores left out.
type SteamSource interface {
	SteamOffers(ctx context.Context, ids []string, country string) (map[string]Current, error)
}

// steamPrices is Steam's offers of a refresh. read holds the ids whose batch was answered (an id read but absent is not
// sold on Steam); Err is set when a batch failed, and the games of that batch keep their stored Steam price.
type steamPrices struct {
	offers map[string]Current
	read   map[string]bool
	Err    error
}

// loadSteam reads Steam's offers of all ids, 200 games per request; nothing (no call) when the source cannot. It stops at
// the first failed batch, keeping what the earlier ones read.
func loadSteam(ctx context.Context, src Source, ids []string, country string) steamPrices {
	ss, ok := src.(SteamSource)
	if !ok || len(ids) == 0 {
		return steamPrices{}
	}
	out := steamPrices{offers: map[string]Current{}, read: map[string]bool{}}
	for rest := ids; len(rest) > 0; {
		n := min(len(rest), MaxOffersBatch)
		got, err := ss.SteamOffers(ctx, rest[:n], country)
		if err != nil {
			out.Err = err
			return out
		}
		for _, id := range rest[:n] {
			out.read[id] = true
		}
		for k, v := range got {
			out.offers[k] = v
		}
		rest = rest[n:]
	}
	return out
}

// steamStep reads and saves Steam's prices of a refresh part. Steam's price is only a comparison, so a failure never
// costs the run its other work: it is noted in rep.SteamNote and the column stays as it was. After a rate limit the
// run makes no more Steam calls (the wishlist part skips its own). Only a timeout or a cancel is returned, to stop the run.
func steamStep(ctx context.Context, d *sql.DB, src Source, t steamTable, ids []string, country string, byID map[string][]int64, rep *Report) error {
	if rep.steamLimited {
		return nil
	}
	steam := loadSteam(ctx, src, ids, country)
	if err := saveSteam(d, t, steam, byID, country); err != nil {
		return err // the database: a real failure
	}
	err := steam.Err
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	var rl *RateLimitError
	rep.steamLimited = errors.As(err, &rl)
	rep.SteamNote = err.Error()
	return nil
}

// steamTable names where saveSteam writes: the price table, its key and the rule that the row still belongs to that
// ITAD game (the owner may fix a match while a refresh runs).
type steamTable struct{ table, key, matched string }

var (
	libSteam  = steamTable{"deal_price", "game_id", `EXISTS (SELECT 1 FROM deal_match WHERE game_id = ?1 AND itad_id = ?2)`}
	wishSteam = steamTable{"wish_price", "appid", `EXISTS (SELECT 1 FROM wish_item WHERE appid = ?1 AND itad_id = ?2 AND hidden_at IS NULL)`}
)

// saveSteam writes Steam's price into the price rows already saved this run (never a new row). The price is kept only
// in the row's currency; a row with neither a price nor a low takes Steam's currency. A game ITAD answered for but Steam
// does not sell gets NULL; a game of a failed batch keeps what it had. Only database errors come back (the read error
// is steam.Err).
func saveSteam(d *sql.DB, t steamTable, steam steamPrices, byID map[string][]int64, country string) error {
	for id, keys := range byID {
		if !steam.read[id] {
			continue
		}
		var price, cut any
		currency := ""
		if o, ok := steam.offers[id]; ok {
			price, cut, currency = o.Price.Cents, o.Cut, o.Price.Currency
		}
		for _, k := range keys {
			// SET reads the row as it was, so the CASEs all see the old currency.
			if _, err := d.Exec(`UPDATE `+t.table+` SET
				steam_price = CASE WHEN currency = ?5 OR (cur_price IS NULL AND low_price IS NULL) THEN ?3 END,
				steam_cut = CASE WHEN currency = ?5 OR (cur_price IS NULL AND low_price IS NULL) THEN ?4 END,
				currency = CASE WHEN ?5 != '' AND cur_price IS NULL AND low_price IS NULL THEN ?5 ELSE currency END
				WHERE `+t.key+` = ?1 AND `+t.matched+`
				AND coalesce((SELECT value FROM setting WHERE key = 'deals_country'), 'ES') = ?6`, k, id, price, cut, currency, country); err != nil {
				return err
			}
		}
	}
	return nil
}

// withChoice puts the ranking's choice in an overview: Current becomes the chosen offer, Alt the hint. The all-time low
// stays as ITAD gave it. A game with no offers keeps the overview as it is.
func withChoice(o Overview, offers []Current, p StorePrefs) Overview {
	if len(offers) == 0 {
		return o
	}
	chosen, alt := Choose(offers, p)
	if chosen == nil {
		return o
	}
	o.Current, o.Alt = chosen, alt
	return o
}
