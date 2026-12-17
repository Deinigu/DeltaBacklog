package deals

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The Steam wishlist section of Deals. Its games are not library games (no `game` row, no status, no flag): they live in
// wish_item / wish_price (migration 021), are shown beside the library's deals and take the same price row, alerts and Hide.
// A wishlist game that is also in the library is shown here, not as the library game (see libKeys).

// ErrUnknownWish: no such game on the wishlist.
var ErrUnknownWish = errors.New("unknown wishlist game")

// The Steam wishlist wins: every game on it is shown in its section, and a library game that matches one is left out of the
// library part while it is on the wishlist, so nothing is shown, priced or alerted twice.

// libKeys is what identifies a library game to a wishlist game: its Steam app id (from the Steam link), its ITAD id (from
// the Deals match) or, for a game that has neither, its title (normalised).
type libKeys struct {
	apps   map[int64][]int64 // library game ids, lowest first
	itad   map[string][]int64
	titles map[string][]int64
}

func loadLibKeys(d *sql.DB) (libKeys, error) {
	k := libKeys{apps: map[int64][]int64{}, itad: map[string][]int64{}, titles: map[string][]int64{}}
	each := func(query string, add func(id int64, value string)) error {
		rows, err := d.Query(query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var value string
			if err := rows.Scan(&id, &value); err != nil {
				return err
			}
			add(id, value)
		}
		return rows.Err()
	}
	// The title only identifies a library game that has nothing better: a game with a Steam link or an ITAD match is told
	// apart by those, so a remake that shares its name with a game in the library (Resident Evil 4) is not taken for it.
	if err := each(`SELECT g.id, g.title FROM game g
		WHERE NOT EXISTS (SELECT 1 FROM game_link l WHERE l.game_id = g.id AND l.kind = 'steam')
		AND NOT EXISTS (SELECT 1 FROM deal_match m WHERE m.game_id = g.id AND m.itad_id IS NOT NULL)
		ORDER BY g.id`, func(id int64, title string) {
		if key := normTitle(title); key != "" {
			k.titles[key] = append(k.titles[key], id)
		}
	}); err != nil {
		return k, err
	}
	if err := each(`SELECT game_id, url FROM game_link WHERE kind = 'steam' ORDER BY game_id`, func(id int64, url string) {
		if m := steamApp.FindStringSubmatch(url); m != nil {
			if app, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				k.apps[app] = append(k.apps[app], id)
			}
		}
	}); err != nil {
		return k, err
	}
	err := each(`SELECT game_id, itad_id FROM deal_match WHERE itad_id IS NOT NULL ORDER BY game_id`, func(id int64, itad string) {
		k.itad[itad] = append(k.itad[itad], id)
	})
	return k, err
}

// find lists the library games a wishlist game is: those found by Steam link first, then by ITAD id, then by title.
func (k libKeys) find(r wishRow) []int64 {
	out := append([]int64{}, k.apps[r.appid]...)
	if r.itadID != "" {
		out = append(out, k.itad[r.itadID]...)
	}
	if r.titled {
		out = append(out, k.titles[normTitle(r.title)]...)
	}
	return out
}

// wishTwins maps each library game that is on the stored wishlist (hidden wishlist games count) to its Steam app ids.
func wishTwins(d *sql.DB) (map[int64][]int64, error) {
	rows, err := loadWishRows(d)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	keys, err := loadLibKeys(d)
	if err != nil {
		return nil, err
	}
	out := map[int64][]int64{}
	for _, r := range rows {
		for _, id := range keys.find(r) {
			if !slices.Contains(out[id], r.appid) {
				out[id] = append(out[id], r.appid)
			}
		}
	}
	return out, nil
}

// notWished is the condition on a `game g` row that leaves the wishlist's games out of the library part. Without a
// wishlist set up (STEAM_ID removed) nothing is left out: what is still stored is not shown anywhere.
func notWished(d *sql.DB, withWishlist bool) (string, error) {
	if !withWishlist {
		return "1", nil
	}
	twins, err := wishTwins(d)
	if err != nil {
		return "", err
	}
	ids := make([]string, 0, len(twins))
	for id := range twins {
		ids = append(ids, strconv.FormatInt(id, 10))
	}
	return "g.id NOT IN (" + strings.Join(ids, ", ") + ")", nil
}

// carryToWishlist hands the last alert of a library game that is now a wishlist game over to the wishlist game, unless
// that one announced something later: the same deal is not told twice, and one still waiting for Telegram is sent once,
// from the wishlist side.
func carryToWishlist(d *sql.DB) error {
	twins, err := wishTwins(d)
	if err != nil {
		return err
	}
	for gameID, apps := range twins {
		for _, appid := range apps {
			// A mute follows too, whatever was or was not announced.
			if _, err := d.Exec(`UPDATE wish_item SET muted = 1 WHERE appid = ? AND EXISTS (SELECT 1 FROM deal_alert WHERE game_id = ? AND muted = 1)`, appid, gameID); err != nil {
				return err
			}
			res, err := d.Exec(`UPDATE wish_item SET (last_alert_price, last_alert_kind, last_alert_at, seen, pending) =
				(SELECT last_alert_price, last_alert_kind, last_alert_at, seen, pending FROM deal_alert WHERE game_id = ?1)
				WHERE appid = ?2 AND EXISTS (SELECT 1 FROM deal_alert a WHERE a.game_id = ?1 AND a.last_alert_at IS NOT NULL
				AND a.last_alert_at > coalesce(wish_item.last_alert_at, ''))`, gameID, appid)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				if _, err := d.Exec(`UPDATE deal_alert SET pending = 0 WHERE game_id = ?`, gameID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// carryToLibrary hands the mute and the last alert of a wishlist game back to a library game it is, for when that one is
// shown on its own again (it left the wishlist, or the wishlist is no longer set up). Only a later alert is copied, so it
// can run again. Not pending: what Telegram has not had yet is dropped.
func carryToLibrary(db interface {
	Exec(string, ...any) (sql.Result, error)
}, gameID, appid int64) error {
	if _, err := db.Exec(`INSERT INTO deal_alert(game_id, muted) SELECT ?, 1 FROM wish_item WHERE appid = ? AND muted = 1
		ON CONFLICT(game_id) DO UPDATE SET muted = 1`, gameID, appid); err != nil {
		return err
	}
	_, err := db.Exec(`INSERT INTO deal_alert(game_id, last_alert_price, last_alert_kind, last_alert_at, seen)
		SELECT ?, last_alert_price, last_alert_kind, last_alert_at, seen FROM wish_item WHERE appid = ? AND last_alert_at IS NOT NULL
		ON CONFLICT(game_id) DO UPDATE SET last_alert_price = excluded.last_alert_price, last_alert_kind = excluded.last_alert_kind,
		last_alert_at = excluded.last_alert_at, seen = excluded.seen, pending = 0
		WHERE excluded.last_alert_at > coalesce(deal_alert.last_alert_at, '')`, gameID, appid)
	return err
}

// carryAllToLibrary is carryToLibrary for every stored wishlist game that is in the library.
func carryAllToLibrary(d *sql.DB) error {
	twins, err := wishTwins(d)
	if err != nil {
		return err
	}
	for gameID, apps := range twins {
		for _, appid := range apps {
			if err := carryToLibrary(d, gameID, appid); err != nil {
				return err
			}
		}
	}
	return nil
}

// wishRow is a wish_item with its cached price.
type wishRow struct {
	appid    int64
	itadID   string
	slug     string
	title    string
	titled   bool // the title came from ITAD (not the placeholder)
	addedAt  string
	matched  string // matched_at, "" = never looked up
	hidden   bool
	muted    bool
	lastP    *int64
	lastKind string
	lastAt   string
	seen     bool
	pending  bool
	price    *PriceData
}

func loadWishRows(d *sql.DB) ([]wishRow, error) {
	rows, err := d.Query(`SELECT w.appid, coalesce(w.itad_id, ''), w.itad_slug, w.title, coalesce(w.added_at, ''), coalesce(w.matched_at, ''),
		w.hidden_at IS NOT NULL, w.muted, w.last_alert_price, coalesce(w.last_alert_kind, ''), coalesce(w.last_alert_at, ''), w.seen, w.pending,
		p.currency, p.cur_shop, p.cur_price, p.cur_regular, p.cur_cut, p.cur_url, p.cur_expiry, p.low_price, p.low_shop, p.low_at, p.low2y_price, p.alt_shop, p.alt_price, p.alt_url, p.steam_price, p.steam_cut, p.fetched_at
		FROM wish_item w LEFT JOIN wish_price p ON p.appid = w.appid ORDER BY w.appid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []wishRow
	for rows.Next() {
		var r wishRow
		var hidden, muted, seen, pending int
		var currency, fetched sql.NullString
		var pd PriceData
		if err := rows.Scan(&r.appid, &r.itadID, &r.slug, &r.title, &r.addedAt, &r.matched, &hidden, &muted, &r.lastP, &r.lastKind, &r.lastAt, &seen, &pending,
			&currency, &pd.Shop, &pd.Price, &pd.Regular, &pd.Cut, &pd.URL, &pd.Expiry, &pd.LowPrice, &pd.LowShop, &pd.LowAt, &pd.Low2y, &pd.AltShop, &pd.AltPrice, &pd.AltURL, &pd.SteamPrice, &pd.SteamCut, &fetched); err != nil {
			return nil, err
		}
		r.hidden, r.muted, r.seen, r.pending = hidden == 1, muted == 1, seen == 1, pending == 1
		r.titled = r.title != placeholderTitle(r.appid)
		if currency.Valid {
			pd.Currency, pd.FetchedAt = currency.String, fetched.String
			r.price = &pd
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// activeWish lists the wishlist games Deals works on: the ones not hidden.
func activeWish(d *sql.DB) ([]wishRow, error) {
	all, err := loadWishRows(d)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, r := range all {
		if !r.hidden {
			out = append(out, r)
		}
	}
	return out, nil
}

// WishAlert is a standing alert of a wishlist game.
type WishAlert struct {
	Kind  string `json:"kind"`
	Price int64  `json:"price"`
	At    string `json:"at"`
	Seen  bool   `json:"seen"`
}

// WishItem is a wishlist game as the Deals page shows it.
type WishItem struct {
	AppID   int64      `json:"appid"`
	ITADID  string     `json:"itad_id"` // "" = ITAD has no such game (or it was not looked up yet: see Matched)
	Matched bool       `json:"matched"` // the lookup was made
	Title   string     `json:"title"`
	Slug    string     `json:"slug"`
	AddedAt string     `json:"added_at"`
	Price   *PriceData `json:"price"`
	Alert   *WishAlert `json:"alert"`
	Muted   bool       `json:"muted"`
	Image   string     `json:"image"`             // file under /covers/ ("steam/123.jpg"), "" until downloaded (the API fills it; see ImageName)
	GameID  int64      `json:"game_id,omitempty"` // the library game it matches, if any
}

// Wishlist is the section: the games shown, the hidden ones, and what the last read said.
type Wishlist struct {
	Items    []WishItem `json:"items"`
	Hidden   []WishItem `json:"hidden"`
	Status   string     `json:"status"`    // why the last read gave nothing new ("" = fine)
	SyncedAt string     `json:"synced_at"` // when the wishlist was last read from Steam
	Unseen   int        `json:"-"`
}

func loadWishlist(d *sql.DB) (Wishlist, error) {
	w := Wishlist{Items: []WishItem{}, Hidden: []WishItem{}}
	rows, err := loadWishRows(d)
	if err != nil {
		return w, err
	}
	keys, err := loadLibKeys(d)
	if err != nil {
		return w, err
	}
	for _, r := range rows {
		it := WishItem{AppID: r.appid, ITADID: r.itadID, Matched: r.matched != "", Title: r.title, Slug: r.slug, AddedAt: r.addedAt, Price: r.price, Muted: r.muted}
		if ids := keys.find(r); len(ids) > 0 {
			it.GameID = ids[0]
		}
		if r.hidden {
			w.Hidden = append(w.Hidden, it)
			continue
		}
		if !r.muted && r.lastKind != "" && r.price != nil && r.price.Price != nil && r.lastP != nil && *r.price.Price <= *r.lastP {
			it.Alert = &WishAlert{Kind: r.lastKind, Price: *r.lastP, At: r.lastAt, Seen: r.seen}
			if !r.seen {
				w.Unseen++
			}
		}
		w.Items = append(w.Items, it)
	}
	w.Status, w.SyncedAt = settingValue(d, "wish_status"), settingValue(d, "wish_synced_at")
	return w, nil
}

func settingValue(d *sql.DB, key string) string {
	var v string
	d.QueryRow(`SELECT value FROM setting WHERE key = ?`, key).Scan(&v)
	return v
}

func setSetting(d *sql.DB, key, value string) error {
	_, err := d.Exec(`INSERT INTO setting(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// SetWishHidden hides a wishlist game from Deals (or shows it again). A hidden game is not refreshed.
func SetWishHidden(d *sql.DB, appid int64, hide bool) error {
	var res sql.Result
	var err error
	if hide {
		res, err = d.Exec(`UPDATE wish_item SET hidden_at = coalesce(hidden_at, ?) WHERE appid = ?`, now(), appid)
	} else {
		res, err = d.Exec(`UPDATE wish_item SET hidden_at = NULL WHERE appid = ?`, appid)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUnknownWish
	}
	return nil
}

// SetWishMuted turns the alerts of a wishlist game off (or on again). Turning them on also unmutes the library games it
// is, whose mute would otherwise be copied back at the next run (see carryToWishlist) with no way to turn it off.
func SetWishMuted(d *sql.DB, appid int64, mute bool) error {
	res, err := d.Exec(`UPDATE wish_item SET muted = ? WHERE appid = ?`, b2i(mute), appid)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUnknownWish
	}
	if mute {
		return nil
	}
	twins, err := wishTwins(d)
	if err != nil {
		return err
	}
	for gameID, apps := range twins {
		if slices.Contains(apps, appid) {
			if _, err := d.Exec(`UPDATE deal_alert SET muted = 0 WHERE game_id = ?`, gameID); err != nil {
				return err
			}
		}
	}
	return nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------------- refresh ----------------

// syncWishlist stores the wishlist as Steam gave it: new games are added, the ones no longer on it (bought, or removed)
// are deleted with their prices and alerts. It is only called with a non-empty list, so a private or failing read never
// empties the section.
func syncWishlist(d *sql.DB, entries []WishEntry) (removed int, err error) {
	twins, err := wishTwins(d) // before anything is deleted: a game that leaves hands its alert back to the library
	if err != nil {
		return 0, err
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	t := now()
	keep := make(map[int64]bool, len(entries))
	for _, e := range entries {
		keep[e.AppID] = true
		var added any
		if e.AddedAt != "" {
			added = e.AddedAt
		}
		if _, err := tx.Exec(`INSERT INTO wish_item(appid, title, added_at, seen_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(appid) DO UPDATE SET added_at = excluded.added_at, seen_at = excluded.seen_at`, e.AppID, placeholderTitle(e.AppID), added, t); err != nil {
			return 0, err
		}
	}
	rows, err := tx.Query(`SELECT appid FROM wish_item`)
	if err != nil {
		return 0, err
	}
	var gone []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		if !keep[id] {
			gone = append(gone, id)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for gameID, apps := range twins {
		for _, appid := range apps {
			if keep[appid] {
				continue
			}
			if err := carryToLibrary(tx, gameID, appid); err != nil {
				return 0, err
			}
		}
	}
	for _, id := range gone {
		if _, err := tx.Exec(`DELETE FROM wish_item WHERE appid = ?`, id); err != nil {
			return 0, err
		}
	}
	return len(gone), tx.Commit()
}

// matchWish looks up the ITAD game of a wishlist game by its Steam app id. A game ITAD does not know is looked up again
// after a week.
func matchWish(ctx context.Context, d *sql.DB, src Source, r wishRow) error {
	g, ok, err := src.LookupAppID(ctx, r.appid)
	if err != nil {
		return err
	}
	if !ok {
		_, err = d.Exec(`UPDATE wish_item SET itad_id = NULL, matched_at = ? WHERE appid = ?`, now(), r.appid)
		return err
	}
	title := g.Title
	if title == "" {
		title = placeholderTitle(r.appid)
	}
	_, err = d.Exec(`UPDATE wish_item SET itad_id = ?, title = ?, itad_slug = ?, matched_at = ? WHERE appid = ?`, g.ID, title, g.Slug, now(), r.appid)
	return err
}

func (r wishRow) needsMatch() bool {
	if r.matched == "" {
		return true
	}
	if r.itadID != "" {
		return false
	}
	at, err := time.Parse(timeFmt, r.matched)
	return err != nil || time.Since(at) > retryUnmatched
}

// syncWishlistFromSteam is the first step of a refresh with a wishlist, before the library part: that part leaves out
// the games on the stored wishlist, so the list has to be the current one, or a game that just left it would come back
// with an old price. A Steam problem is reported in rep.WishNote and never fails the run; the stored list stays and nil
// entries are returned.
func syncWishlistFromSteam(ctx context.Context, d *sql.DB, wl WishlistSource, rep *Report) ([]WishEntry, error) {
	entries, err := wl.Wishlist(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrWishlistEmpty) {
			rep.WishNote = err.Error()
		} else {
			rep.WishNote = "Steam wishlist: " + err.Error() // Steam errors never carry the SteamID (see Steam.Wishlist)
		}
		if e := setSetting(d, "wish_status", rep.WishNote); e != nil {
			return nil, e
		}
		return nil, carryToWishlist(d) // the stored list stays in use
	}
	if _, err := syncWishlist(d, entries); err != nil {
		return nil, err
	}
	// The library list leaves these games out from now on, so their standing alerts move over now: the app's Refresh
	// never runs Evaluate.
	if err := carryToWishlist(d); err != nil {
		return nil, err
	}
	if err := setSetting(d, "wish_status", ""); err != nil {
		return nil, err
	}
	return entries, setSetting(d, "wish_synced_at", now())
}

// refreshWishlist matches the new games of the stored wishlist with ITAD and reads the prices of all (entries: what Steam
// just sent, nil when it could not be read),
// like the library's refresh (same pacing through src, same stale-write guards). done/total carry on the progress of the
// library part.
func refreshWishlist(ctx context.Context, d *sql.DB, src Source, opt Options, entries []WishEntry, rep Report, done, total int) (Report, error) {
	stop := func(err error) (Report, error) {
		var rl *RateLimitError
		if errors.As(err, &rl) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			rep.Stopped = err.Error()
			return rep, nil
		}
		return rep, err
	}
	active, err := activeWish(d)
	if err != nil {
		return rep, err
	}
	rep.WishGames = len(active)
	var todo []wishRow
	for _, r := range active {
		if r.needsMatch() {
			todo = append(todo, r)
		}
	}
	total += len(todo) + len(active)
	progress := func() {
		if opt.Progress != nil {
			opt.Progress(done, total)
		}
	}
	progress()
	nameWishGames(ctx, d, opt.Wishlist, active)
	syncWishImages(ctx, opt.Wishlist, active)
	pruneImages(opt.Wishlist, d, entries)
	// Matching, in bulk when the source can. A rate limit here only ends the matching: what is matched is still priced
	// below, and the games not looked up yet wait for the next run.
	var cut error
	if bulk, ok := src.(BulkSource); ok {
		cut = matchWishBulk(ctx, d, bulk, todo, func(n int) { done += n; progress() })
	} else {
		for _, r := range todo {
			if cut = matchWish(ctx, d, src, r); cut != nil {
				break
			}
			done++
			progress()
		}
	}
	// Whatever ended the matching (a rate limit, a timeout, an error of the lookup), what is matched is still priced below
	// and the problem is reported at the end.
	// A new entry may only now be known as a library game (it got its name or ITAD id above): move its alert too.
	if err := carryToWishlist(d); err != nil {
		return rep, err
	}
	// Look again: the prices are read for the ITAD ids just stored.
	if active, err = activeWish(d); err != nil {
		return rep, err
	}
	byID := map[string][]int64{}
	var ids []string
	for _, r := range active {
		if r.itadID == "" {
			if r.matched != "" {
				rep.WishUnmatched++
			}
			done++
			continue
		}
		if _, seen := byID[r.itadID]; !seen {
			ids = append(ids, r.itadID)
		}
		byID[r.itadID] = append(byID[r.itadID], r.appid)
	}
	progress()
	country := Country(d)
	prefs := LoadStorePrefs(d)
	ctx = Scoped(ctx, prefs)
	offers, err := loadOffers(ctx, src, ids, country, prefs)
	if err != nil {
		return stop(err)
	}
	steam := loadSteam(ctx, src, ids, country) // Steam's price to compare: one batched call per 200 games
	if isStop(steam.Err) {
		return stop(steam.Err)
	} else if steam.Err != nil {
		rep.SteamNote = steam.Err.Error()
	}
	for len(ids) > 0 {
		n := min(len(ids), MaxBatch)
		batch := ids[:n]
		ids = ids[n:]
		res, err := src.Overview(ctx, batch, country)
		if err != nil {
			return stop(err)
		}
		for _, id := range batch {
			for _, appid := range byID[id] {
				ok, err := saveWishPrice(d, appid, id, country, withSteam(withChoice(res[id], offers[id], prefs), steam, id))
				if err != nil {
					return rep, err
				}
				if ok {
					rep.WishPriced++
				}
				done++
			}
		}
		progress()
	}
	if cut != nil {
		if isStop(cut) {
			return stop(cut)
		}
		rep.Stopped = "matching the wishlist failed: " + cut.Error() // the lookup's errors are fixed texts, never the key
	}
	return rep, nil
}

// isStop: an error that ends a run with what it has saved (a rate limit, a timeout or a cancel), not a failure.
func isStop(err error) bool {
	var rl *RateLimitError
	return errors.As(err, &rl) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// nameWishGames gives the games that still carry the placeholder title the name Steam has for them, one request per
// MaxTitleBatch games. A source that cannot name games, or an error, leaves the placeholder; a game Steam cannot name
// (delisted, region-locked) keeps "Steam app <id>" and is asked about again at the next run (one cheap Steam request).
func nameWishGames(ctx context.Context, d *sql.DB, wl WishlistSource, active []wishRow) {
	ts, ok := wl.(TitleSource)
	if !ok {
		return
	}
	var need []int64
	for _, r := range active {
		if !r.titled {
			need = append(need, r.appid)
		}
	}
	for len(need) > 0 {
		n := min(len(need), MaxTitleBatch)
		names, err := ts.Titles(ctx, need[:n])
		need = need[n:]
		if err != nil {
			return
		}
		for id, name := range names {
			if _, err := d.Exec(`UPDATE wish_item SET title = ? WHERE appid = ? AND title = ?`, name, id, placeholderTitle(id)); err != nil {
				return
			}
		}
	}
}

// syncWishImages brings the pictures of the active games into the local cache (a few batched requests, only for the games
// that have no picture yet). A source without pictures, or an error, leaves the coloured initials.
func syncWishImages(ctx context.Context, wl WishlistSource, active []wishRow) {
	is, ok := wl.(ImageSource)
	if !ok {
		return
	}
	ids := make([]int64, 0, len(active))
	for _, r := range active {
		ids = append(ids, r.appid)
	}
	is.SyncImages(ctx, ids)
}

// pruneImages drops the cached pictures of apps that are neither on the wishlist Steam just sent nor library games.
func pruneImages(wl WishlistSource, d *sql.DB, entries []WishEntry) {
	is, ok := wl.(ImageSource)
	if !ok || len(entries) == 0 {
		return
	}
	keep := make([]int64, 0, len(entries))
	for _, e := range entries {
		keep = append(keep, e.AppID)
	}
	if games, err := watchedGames(d, false); err == nil { // also the ones on the wishlist: they may leave it
		for _, g := range games {
			if g.appID > 0 {
				keep = append(keep, g.appID)
			}
		}
	} else {
		return // not sure what the library needs: keep everything
	}
	is.PruneImages(keep)
}

// matchWishBulk looks up the ITAD ids of the games in todo with the bulk endpoint, MaxLookupBatch per request. It stops at the
// first error and returns it; what earlier chunks found is saved. counted is told how many games each chunk settled.
func matchWishBulk(ctx context.Context, d *sql.DB, bulk BulkSource, todo []wishRow, counted func(int)) error {
	for len(todo) > 0 {
		n := min(len(todo), MaxLookupBatch)
		chunk := todo[:n]
		todo = todo[n:]
		ids := make([]int64, len(chunk))
		for i, r := range chunk {
			ids[i] = r.appid
		}
		found, err := bulk.LookupAppIDs(ctx, ids)
		if err != nil {
			return err
		}
		for _, r := range chunk {
			if itad, ok := found[r.appid]; ok {
				// The title (from Steam) stays; a game Steam could not name keeps the placeholder.
				_, err = d.Exec(`UPDATE wish_item SET itad_id = ?, matched_at = ? WHERE appid = ?`, itad, now(), r.appid)
			} else {
				_, err = d.Exec(`UPDATE wish_item SET itad_id = NULL, matched_at = ? WHERE appid = ?`, now(), r.appid)
			}
			if err != nil {
				return err
			}
		}
		counted(len(chunk))
	}
	return nil
}

// saveWishPrice is savePrice for a wishlist game: it does nothing (and says false) unless the game is still on the
// wishlist, still matched with that ITAD game, not hidden, and the country is still the one the prices were read for.
func saveWishPrice(d *sql.DB, appid int64, itadID, country string, o Overview) (bool, error) {
	currency, shop, price, regular, cut, curURL, expiry, lowPrice, lowShop, lowAt := priceArgs(o)
	altShop, altPrice, altURL := altArgs(o)
	steamPrice, steamCut, keepSteam := steamArgs(o)
	res, err := d.Exec(`INSERT INTO wish_price(appid, currency, cur_shop, cur_price, cur_regular, cur_cut, cur_url, cur_expiry,
		low_price, low_shop, low_at, fetched_at, alt_shop, alt_price, alt_url, steam_price, steam_cut)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?15, ?16, ?17, ?18, ?19
		WHERE EXISTS (SELECT 1 FROM wish_item WHERE appid = ?1 AND itad_id = ?13 AND hidden_at IS NULL)
		AND coalesce((SELECT value FROM setting WHERE key = 'deals_country'), 'ES') = ?14
		ON CONFLICT(appid) DO UPDATE SET currency = excluded.currency, cur_shop = excluded.cur_shop, cur_price = excluded.cur_price,
		cur_regular = excluded.cur_regular, cur_cut = excluded.cur_cut, cur_url = excluded.cur_url, cur_expiry = excluded.cur_expiry,
		low_price = excluded.low_price, low_shop = excluded.low_shop, low_at = excluded.low_at, fetched_at = excluded.fetched_at,
		alt_shop = excluded.alt_shop, alt_price = excluded.alt_price, alt_url = excluded.alt_url,
		steam_price = CASE WHEN ?20 AND wish_price.currency = excluded.currency THEN wish_price.steam_price ELSE excluded.steam_price END,
		steam_cut = CASE WHEN ?20 AND wish_price.currency = excluded.currency THEN wish_price.steam_cut ELSE excluded.steam_cut END`,
		appid, currency, shop, price, regular, cut, curURL, expiry, lowPrice, lowShop, lowAt, now(), itadID, country, altShop, altPrice, altURL, steamPrice, steamCut, keepSteam)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---------------- alerts ----------------

// evaluateWish is Evaluate for the wishlist: same rule, same cooldown, recorded in wish_item.
func evaluateWish(d *sql.DB, now, fetchedSince time.Time) ([]Alert, error) {
	active, err := activeWish(d)
	if err != nil {
		return nil, err
	}
	var out []Alert
	for _, r := range active {
		p := r.price
		if p == nil {
			continue
		}
		kind := alertKind(p.Price, p.Cut, p.LowPrice, p.Low2y)
		if kind == "" || !alertDue(r.muted, p.FetchedAt, deref(p.Expiry), *p.Price, r.lastP, r.lastAt, now, fetchedSince) {
			continue
		}
		out = append(out, Alert{AppID: r.appid, Title: r.title, Kind: kind, Price: *p.Price, Currency: p.Currency, Cut: *p.Cut, Shop: deref(p.Shop), URL: deref(p.URL), Regular: deref64(p.Regular), Low: deref64(p.LowPrice), LowAt: deref(p.LowAt), AltShop: deref(p.AltShop), AltPrice: deref64(p.AltPrice)})
	}
	for _, a := range out {
		if _, err := d.Exec(`UPDATE wish_item SET last_alert_price = ?, last_alert_kind = ?, last_alert_at = ?, seen = 0, pending = 1 WHERE appid = ?`,
			a.Price, a.Kind, now.UTC().Format(timeFmt), a.AppID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func deref64(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// pendingWishAlerts: the wishlist alerts that still have to reach Telegram and still stand.
func pendingWishAlerts(d *sql.DB, now time.Time) ([]Alert, error) {
	active, err := activeWish(d)
	if err != nil {
		return nil, err
	}
	var out []Alert
	for _, r := range active {
		p := r.price
		if !r.pending || r.muted || r.lastKind == "" || p == nil || p.Price == nil || r.lastP == nil || *p.Price > *r.lastP || expired(deref(p.Expiry), now) {
			continue
		}
		cut := 0
		if p.Cut != nil {
			cut = *p.Cut
		}
		out = append(out, Alert{AppID: r.appid, Title: r.title, Kind: r.lastKind, Price: *p.Price, Currency: p.Currency, Cut: cut, Shop: deref(p.Shop), URL: deref(p.URL), Regular: deref64(p.Regular), Low: deref64(p.LowPrice), LowAt: deref(p.LowAt), AltShop: deref(p.AltShop), AltPrice: deref64(p.AltPrice)})
	}
	return out, nil
}

// fillWishTwoYearLows is fillTwoYearLows for the wishlist: the price history is read only for a game on sale above its
// historical low whose two-year low was not read within a week.
func fillWishTwoYearLows(ctx context.Context, d *sql.DB, hs HistorySource, now time.Time, budget *int) error {
	active, err := activeWish(d)
	if err != nil {
		return err
	}
	var todo []wishRow
	cutoff := now.Add(-historyTTL).UTC().Format(timeFmt)
	for _, r := range active {
		p := r.price
		if r.itadID == "" || p == nil || p.Price == nil || p.Cut == nil || *p.Cut <= 0 || p.LowPrice == nil || *p.Price <= *p.LowPrice {
			continue
		}
		var checked sql.NullString
		d.QueryRow(`SELECT low2y_checked_at FROM wish_price WHERE appid = ?`, r.appid).Scan(&checked)
		if checked.Valid && checked.String >= cutoff {
			continue
		}
		todo = append(todo, r)
	}
	country := Country(d)
	ctx = Scoped(ctx, LoadStorePrefs(d)) // the two-year low of the listed stores alone, when only those count
	for _, r := range todo {
		if *budget <= 0 {
			return nil
		}
		*budget--
		low, ok, err := hs.LowSince(ctx, r.itadID, country, now.Add(-HistoryWindow))
		if err != nil {
			var rl *RateLimitError
			if errors.As(err, &rl) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		var cents any
		if ok && low.Currency == r.price.Currency {
			cents = low.Cents
		}
		if _, err := d.Exec(`UPDATE wish_price SET low2y_price = ?, low2y_checked_at = ? WHERE appid = ?
			AND EXISTS (SELECT 1 FROM wish_item WHERE appid = ?3 AND itad_id = ?4 AND hidden_at IS NULL)
			AND coalesce((SELECT value FROM setting WHERE key = 'deals_country'), 'ES') = ?5`,
			cents, now.UTC().Format(timeFmt), r.appid, r.itadID, country); err != nil {
			return err
		}
	}
	return nil
}

func (r Report) wishString() string {
	switch {
	case r.WishNote != "":
		return " " + r.WishNote
	case r.WishGames > 0:
		s := fmt.Sprintf(" Wishlist: %d %s priced", r.WishPriced, plural(r.WishPriced, "game", "games"))
		if rest := r.WishGames - r.WishPriced - r.WishUnmatched; rest > 0 { // a rate limit cut the run short
			s = fmt.Sprintf(" Wishlist: %d of %d priced; the rest next run", r.WishPriced, r.WishGames-r.WishUnmatched)
		}
		if r.WishUnmatched > 0 {
			s += fmt.Sprintf(", %d without a match", r.WishUnmatched)
		}
		return s + "."
	}
	return ""
}
