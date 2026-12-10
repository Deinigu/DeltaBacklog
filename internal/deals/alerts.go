package deals

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"
)

// The two kinds of alert. The alert rule: the best price right now (on sale) is at or below the historical low
// (KindHistorical), or else at or below the lowest price of the last two years (KindTwoYear).
const (
	KindHistorical = "historical"
	KindTwoYear    = "two_year"
)

// KindLabel is how a kind reads in a message.
func KindLabel(kind string) string {
	if kind == KindHistorical {
		return "historical low"
	}
	return "lowest in 2 years"
}

const (
	// Cooldown: an alert for the same game is repeated only after this long, or at a lower price.
	Cooldown = 30 * 24 * time.Hour
	// HistoryWindow is "two years".
	HistoryWindow = 2 * 365 * 24 * time.Hour
	// historyTTL: a two-year low read less than this long ago is trusted (the window moves slowly).
	historyTTL = 7 * 24 * time.Hour
	// maxSingles: more alerts than this in one run go out as one message.
	maxSingles = 3
	// HistoryBudget: the most price-history requests (two-year lows) one run makes, library and wishlist together.
	HistoryBudget = 15
	// lockStale: a run that left its lock behind (a crash) is forgotten after this long. Longer than the 20 minutes a run may take.
	lockStale = 30 * time.Minute
)

// ErrBusy: another price run (the app's Refresh or the scheduled check) is going on.
var ErrBusy = errors.New("another price check is running")

// Who holds the run lock.
const (
	HolderApp   = "app"
	HolderCheck = "check"
)

// BusyError is the error of AcquireRun when the lock is taken; Is(ErrBusy) is true. Holder says who has it ("app" or
// "check"; empty when unknown). A holder that crashed leaves the lock behind until lockStale has passed.
type BusyError struct{ Holder string }

func (e *BusyError) Error() string        { return ErrBusy.Error() }
func (e *BusyError) Is(target error) bool { return target == ErrBusy }

// pendingMax: an alert that did not reach Telegram is retried for this long, then dropped.
const pendingMax = 3 * 24 * time.Hour

const timeFmt = "2006-01-02T15:04:05Z"

// AcquireRun takes the lock that keeps the app's refresh and `deals-check` from running together. It is a row in the
// database, so it holds across processes: "<time> <holder> <random>". A lock older than lockStale (a crash) is taken
// over. The returned func gives back only this caller's own lock, never one that took over from it.
func AcquireRun(d *sql.DB, holder string) (release func(), err error) {
	var nonce [4]byte
	rand.Read(nonce[:])
	mine := fmt.Sprintf("%s %s %x", time.Now().UTC().Format(timeFmt), holder, nonce)
	res, err := d.Exec(`INSERT INTO setting(key, value) VALUES ('deals_run', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value WHERE substr(setting.value, 1, 20) < ?`,
		mine, time.Now().Add(-lockStale).UTC().Format(timeFmt))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var v string
		d.QueryRow(`SELECT value FROM setting WHERE key = 'deals_run'`).Scan(&v)
		busy := &BusyError{}
		if f := strings.Fields(v); len(f) >= 2 {
			busy.Holder = f[1]
		}
		return nil, busy
	}
	return func() { d.Exec(`DELETE FROM setting WHERE key = 'deals_run' AND value = ?`, mine) }, nil
}

// alertKind applies the rule to one price (cents). Only a price that is a discount counts: a game that never left
// its full price is not "at its low".
func alertKind(price *int64, cut *int, low, low2y *int64) string {
	if price == nil || cut == nil || *cut <= 0 {
		return ""
	}
	if low != nil && *price <= *low {
		return KindHistorical
	}
	if low2y != nil && *price <= *low2y {
		return KindTwoYear
	}
	return ""
}

// Alert is a deal worth telling the owner about.
type Alert struct {
	GameID   int64
	AppID    int64 // Steam app id of a wishlist game (then GameID is 0)
	Title    string
	Kind     string
	Price    int64
	Currency string
	Cut      int
	Shop     string
	URL      string
	Regular  int64  // the regular price (0 = unknown)
	Low      int64  // the historical low as read (0 = unknown)
	LowAt    string // when that low was seen (RFC 3339, may be empty)
	AltShop  string // a clearly cheaper offer at a lower-ranked shop, for the message only (see Choose); "" = none
	AltPrice int64
}

// expired reports whether a deal's end time (RFC 3339, empty = none given) has passed.
func expired(expiry string, now time.Time) bool {
	t, err := time.Parse(time.RFC3339, expiry)
	return err == nil && !t.After(now)
}

// Evaluate applies the rule to the cached prices of the watched games, skips muted games and deals already announced
// (see Cooldown), records what it returns (unseen in the app, and pending for Telegram) and returns it. Only prices read
// at or after fetchedSince count (a refresh that stopped halfway leaves older prices, whose sale may be over), and never
// a deal whose end time has passed.
func Evaluate(d *sql.DB, now, fetchedSince time.Time, withWishlist bool) ([]Alert, error) {
	carry := carryAllToLibrary // no wishlist set up (any more): what is stored of it goes back to the library games
	if withWishlist {
		carry = carryToWishlist
	}
	if err := carry(d); err != nil {
		return nil, err
	}
	only, err := notWished(d, withWishlist)
	if err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT p.game_id, g.title, p.currency, coalesce(p.cur_shop, ''), p.cur_price, p.cur_cut, coalesce(p.cur_url, ''),
		p.low_price, p.low2y_price, coalesce(a.muted, 0), a.last_alert_price, coalesce(a.last_alert_at, ''), p.fetched_at, coalesce(p.cur_expiry, ''),
			coalesce(p.cur_regular, 0), coalesce(p.low_at, ''), coalesce(p.alt_shop, ''), coalesce(p.alt_price, 0)
		FROM deal_price p JOIN game g ON g.id = p.game_id LEFT JOIN deal_alert a ON a.game_id = p.game_id
		WHERE ` + watchedSQL + ` AND ` + only + ` ORDER BY g.title_sort, g.id`)
	if err != nil {
		return nil, err
	}
	var out []Alert
	for rows.Next() {
		var a Alert
		var price, low, low2y, lastPrice *int64
		var cut *int
		var muted int
		var lastAt, fetchedAt, expiry string
		if err := rows.Scan(&a.GameID, &a.Title, &a.Currency, &a.Shop, &price, &cut, &a.URL, &low, &low2y, &muted, &lastPrice, &lastAt, &fetchedAt, &expiry, &a.Regular, &a.LowAt, &a.AltShop, &a.AltPrice); err != nil {
			rows.Close()
			return nil, err
		}
		a.Kind = alertKind(price, cut, low, low2y)
		if a.Kind == "" || !alertDue(muted == 1, fetchedAt, expiry, *price, lastPrice, lastAt, now, fetchedSince) {
			continue
		}
		a.Price, a.Cut = *price, *cut
		if low != nil {
			a.Low = *low
		}
		out = append(out, a)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var wish []Alert // the wishlist only when a Steam wishlist is set up: with STEAM_ID removed, its leftovers stay silent
	if withWishlist {
		if wish, err = evaluateWish(d, now, fetchedSince); err != nil {
			return nil, err
		}
	}
	for _, a := range out {
		if _, err := d.Exec(`INSERT INTO deal_alert(game_id, last_alert_price, last_alert_kind, last_alert_at, seen, pending) VALUES (?, ?, ?, ?, 0, 1)
			ON CONFLICT(game_id) DO UPDATE SET last_alert_price = excluded.last_alert_price, last_alert_kind = excluded.last_alert_kind,
			last_alert_at = excluded.last_alert_at, seen = 0, pending = 1`, a.GameID, a.Price, a.Kind, now.UTC().Format(timeFmt)); err != nil {
			return nil, err
		}
	}
	return append(out, wish...), nil
}

// alertDue is the part of the alert rule that does not depend on the kind: the alert is not muted, the price was read
// at or after fetchedSince, the deal has not ended, and the same deal was not announced already (at this price or a lower
// one, less than Cooldown ago).
func alertDue(muted bool, fetchedAt, expiry string, price int64, lastPrice *int64, lastAt string, now, fetchedSince time.Time) bool {
	if muted || fetchedAt < fetchedSince.UTC().Format(timeFmt) || expired(expiry, now) {
		return false
	}
	if at, err := time.Parse(timeFmt, lastAt); err == nil && lastPrice != nil && price >= *lastPrice && now.Sub(at) < Cooldown {
		return false
	}
	return true
}

// AlertInfo is a standing alert, for the app: the game's price is still at or below the one announced.
type AlertInfo struct {
	GameID int64  `json:"game_id"`
	Kind   string `json:"kind"`
	Price  int64  `json:"price"`
	At     string `json:"at"`
	Seen   bool   `json:"seen"`
}

// loadAlerts lists the standing alerts of the watched games (not muted).
func loadAlerts(d *sql.DB, watched string) ([]AlertInfo, error) {
	rows, err := d.Query(`SELECT a.game_id, a.last_alert_kind, a.last_alert_price, a.last_alert_at, a.seen
		FROM deal_alert a JOIN deal_price p ON p.game_id = a.game_id JOIN game g ON g.id = a.game_id
		WHERE a.muted = 0 AND a.last_alert_kind IS NOT NULL AND p.cur_price IS NOT NULL AND p.cur_price <= a.last_alert_price
		AND ` + watched + ` ORDER BY a.last_alert_at DESC, a.game_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AlertInfo{}
	for rows.Next() {
		var a AlertInfo
		var seen int
		if err := rows.Scan(&a.GameID, &a.Kind, &a.Price, &a.At, &seen); err != nil {
			return nil, err
		}
		a.Seen = seen == 1
		out = append(out, a)
	}
	return out, rows.Err()
}

func loadMuted(d *sql.DB, watched string) ([]int64, error) {
	return gameIDs(d, watched+` AND EXISTS (SELECT 1 FROM deal_alert a WHERE a.game_id = g.id AND a.muted = 1)`)
}

// SetMuted turns the alerts of one game off (or on again). Turning them on also unmutes the stored wishlist games it is,
// whose mute would otherwise be copied back when no wishlist is set up (see carryToLibrary).
func SetMuted(d *sql.DB, gameID int64, mute bool) error {
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM game WHERE id = ?`, gameID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrUnknownGame
	}
	v := 0
	if mute {
		v = 1
	}
	if _, err := d.Exec(`INSERT INTO deal_alert(game_id, muted) VALUES (?, ?) ON CONFLICT(game_id) DO UPDATE SET muted = excluded.muted`, gameID, v); err != nil {
		return err
	}
	if mute {
		return nil
	}
	twins, err := wishTwins(d)
	if err != nil {
		return err
	}
	for _, appid := range twins[gameID] {
		if _, err := d.Exec(`UPDATE wish_item SET muted = 0 WHERE appid = ?`, appid); err != nil {
			return err
		}
	}
	return nil
}

// MarkSeen records that the owner has opened Deals: the alerts stop counting as new.
func MarkSeen(d *sql.DB) error {
	if _, err := d.Exec(`UPDATE wish_item SET seen = 1 WHERE seen = 0`); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE deal_alert SET seen = 1 WHERE seen = 0`)
	return err
}

// ---------------- the two-year low ----------------

// fillTwoYearLows reads the two-year low of the games that may need it. ITAD's overview has the all-time low only, so
// the price history is asked, one call per game, only for a game that is on sale above its historical low (at the low
// the alert is "historical low" anyway) and whose two-year low was not read within a week. A rate limit ends the step.
func fillTwoYearLows(ctx context.Context, d *sql.DB, hs HistorySource, now time.Time, withWishlist bool) error {
	budget := HistoryBudget
	only, err := notWished(d, withWishlist)
	if err != nil {
		return err
	}
	rows, err := d.Query(`SELECT p.game_id, m.itad_id, p.currency FROM deal_price p
		JOIN deal_match m ON m.game_id = p.game_id JOIN game g ON g.id = p.game_id
		WHERE `+watchedSQL+` AND `+only+` AND m.itad_id IS NOT NULL AND p.cur_price IS NOT NULL AND p.cur_cut > 0
		AND p.low_price IS NOT NULL AND p.cur_price > p.low_price
		AND (p.low2y_checked_at IS NULL OR p.low2y_checked_at < ?) ORDER BY p.game_id`, now.Add(-historyTTL).UTC().Format(timeFmt))
	if err != nil {
		return err
	}
	type job struct {
		id       int64
		itad     string
		currency string
	}
	var todo []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.id, &j.itad, &j.currency); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, j)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	country := Country(d)
	ctx = Scoped(ctx, LoadStorePrefs(d)) // the two-year low of the listed stores alone, when only those count
	for _, j := range todo {
		if budget <= 0 {
			return nil // the rest next run: the history calls never starve the price steps of the next one
		}
		budget--
		low, ok, err := hs.LowSince(ctx, j.itad, country, now.Add(-HistoryWindow))
		if err != nil {
			var rl *RateLimitError
			if errors.As(err, &rl) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		var cents any
		if ok && low.Currency == j.currency {
			cents = low.Cents
		}
		// Same guards as savePrice: the game is still matched with this ITAD game, still watched, same country.
		if _, err := d.Exec(`UPDATE deal_price SET low2y_price = ?, low2y_checked_at = ? WHERE game_id = ?
			AND EXISTS (SELECT 1 FROM deal_match WHERE game_id = ?3 AND itad_id = ?4)
			AND EXISTS (SELECT 1 FROM game g WHERE g.id = ?3 AND `+watchedSQL+`)
			AND coalesce((SELECT value FROM setting WHERE key = 'deals_country'), 'ES') = ?5`,
			cents, now.UTC().Format(timeFmt), j.id, j.itad, country); err != nil {
			return err
		}
	}
	if !withWishlist {
		return nil
	}
	return fillWishTwoYearLows(ctx, d, hs, now, &budget)
}

// ---------------- the scheduled check ----------------

// CheckResult is what a `deals-check` run did.
type CheckResult struct {
	Report Report
	Alerts []Alert
	Sent   bool // a notifier was set up and took the messages
}

// Check is the scheduled run (every 6 hours): it refreshes the prices (same rules as the app's Refresh), reads the two-year lows that are
// needed, applies the alert rule and sends the alerts to notify (nil: only recorded for the app). The caller holds AcquireRun.
func Check(ctx context.Context, d *sql.DB, src Source, notify Notifier) (CheckResult, error) {
	return CheckWith(ctx, d, src, nil, notify)
}

// CheckWith is Check with the Steam wishlist (nil: none) read and priced along with the library.
func CheckWith(ctx context.Context, d *sql.DB, src Source, wl WishlistSource, notify Notifier) (CheckResult, error) {
	var res CheckResult
	runStart := time.Now()
	rep, err := Refresh(ctx, d, src, Options{Wishlist: wl})
	res.Report = rep
	if err != nil {
		return res, err
	}
	now := time.Now()
	if hs, ok := src.(HistorySource); ok && rep.Stopped == "" {
		if err := fillTwoYearLows(ctx, d, hs, now, wl != nil); err != nil {
			return res, err
		}
	}
	if res.Alerts, err = Evaluate(d, now, runStart, wl != nil); err != nil {
		return res, err
	}
	if notify == nil { // no Telegram: the alerts are for the app only, and must not queue up for a bot set up later
		if _, err := d.Exec(`UPDATE wish_item SET pending = 0 WHERE pending = 1`); err != nil {
			return res, err
		}
		_, err := d.Exec(`UPDATE deal_alert SET pending = 0 WHERE pending = 1`)
		return res, err
	}
	return res, deliver(ctx, d, notify, now, wl != nil, &res)
}

// deliver sends the alerts that have not reached Telegram yet: the new ones and those an earlier run could not send,
// while they still stand. A message that fails does not stop the others; its alerts stay pending for the next run.
func deliver(ctx context.Context, d *sql.DB, notify Notifier, now time.Time, withWishlist bool, res *CheckResult) error {
	if _, err := d.Exec(`UPDATE deal_alert SET pending = 0 WHERE pending = 1 AND last_alert_at < ?`, now.Add(-pendingMax).UTC().Format(timeFmt)); err != nil {
		return err
	}
	if _, err := d.Exec(`UPDATE wish_item SET pending = 0 WHERE pending = 1 AND last_alert_at < ?`, now.Add(-pendingMax).UTC().Format(timeFmt)); err != nil {
		return err
	}
	pend, err := pendingAlerts(d, now, withWishlist)
	if err != nil {
		return err
	}
	if withWishlist {
		wishPend, err := pendingWishAlerts(d, now)
		if err != nil {
			return err
		}
		pend = append(pend, wishPend...)
	} else if _, err := d.Exec(`UPDATE wish_item SET pending = 0 WHERE pending = 1`); err != nil {
		return err
	}
	groups := messageGroups(pend)
	failed := map[int]error{} // index in groups → why it was not delivered
	send := func(i int) error {
		m := groups[i]
		if err := notify.Send(ctx, m.text, m.preview); err != nil {
			failed[i] = err
			return nil
		}
		delete(failed, i)
		for _, id := range m.ids {
			if _, err := d.Exec(`UPDATE deal_alert SET pending = 0 WHERE game_id = ?`, id); err != nil {
				return err
			}
		}
		for _, id := range m.wish {
			if _, err := d.Exec(`UPDATE wish_item SET pending = 0 WHERE appid = ?`, id); err != nil {
				return err
			}
		}
		res.Sent = true
		return nil
	}
	for i := range groups {
		if err := send(i); err != nil {
			return err
		}
	}
	// Telegram's outages are short: wait once and try the messages that failed for a temporary reason again.
	if retry := temporaryFailures(groups, failed); len(retry) > 0 && sleepCtx(ctx, DeliveryRetryDelay) {
		for _, i := range retry {
			if err := send(i); err != nil {
				return err
			}
		}
	}
	if len(failed) == 0 {
		_, err := d.Exec(`DELETE FROM setting WHERE key = 'deals_undelivered_since'`)
		return err
	}
	// The first failure of a streak is kept, so the caller can tell a short outage from one that lasts.
	since := now
	if _, err := d.Exec(`INSERT INTO setting(key, value) VALUES ('deals_undelivered_since', ?) ON CONFLICT(key) DO NOTHING`,
		now.UTC().Format(timeFmt)); err != nil {
		return err
	}
	var v string
	if d.QueryRow(`SELECT value FROM setting WHERE key = 'deals_undelivered_since'`).Scan(&v) == nil {
		if t, err := time.Parse(timeFmt, v); err == nil {
			since = t
		}
	}
	ue := &UndeliveredError{Since: since, Temporary: true}
	for i := range groups {
		if err, ok := failed[i]; ok {
			if ue.First == nil {
				ue.First = err
			}
			ue.Temporary = ue.Temporary && IsTemporary(err)
		}
	}
	return ue
}

// DeliveryRetryDelay is how long a check waits before it sends the messages that failed for a temporary reason once
// more. Tests set it to 0.
var DeliveryRetryDelay = 30 * time.Second

// UndeliveredError is a check whose alerts were not all delivered. They stay pending and are tried again at the next
// check. Temporary: every failure was a TemporaryError. Since: when the current streak of failed deliveries began.
type UndeliveredError struct {
	First     error
	Since     time.Time
	Temporary bool
}

func (e *UndeliveredError) Error() string {
	return "some alerts were not delivered and are tried again at the next check: " + e.First.Error()
}

func (e *UndeliveredError) Unwrap() error { return e.First }

// temporaryFailures lists, in order, the failed groups whose failure was temporary.
func temporaryFailures(groups []message, failed map[int]error) []int {
	var out []int
	for i := range groups {
		if err, ok := failed[i]; ok && IsTemporary(err) {
			out = append(out, i)
		}
	}
	return out
}

// sleepCtx waits for d, or less when ctx ends; it reports whether the wait ran to its end.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// pendingAlerts lists the alerts that still have to be sent to Telegram and still stand: watched, not muted, the price
// is still at or below the announced one and its deal has not ended.
func pendingAlerts(d *sql.DB, now time.Time, withWishlist bool) ([]Alert, error) {
	only, err := notWished(d, withWishlist)
	if err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT a.game_id, g.title, a.last_alert_kind, p.cur_price, p.currency, coalesce(p.cur_cut, 0), coalesce(p.cur_shop, ''),
		coalesce(p.cur_url, ''), coalesce(p.cur_expiry, ''),
			coalesce(p.cur_regular, 0), coalesce(p.low_price, 0), coalesce(p.low_at, ''), coalesce(p.alt_shop, ''), coalesce(p.alt_price, 0)
		FROM deal_alert a JOIN deal_price p ON p.game_id = a.game_id JOIN game g ON g.id = a.game_id
		WHERE a.pending = 1 AND a.muted = 0 AND a.last_alert_kind IS NOT NULL AND p.cur_price IS NOT NULL AND p.cur_price <= a.last_alert_price
		AND ` + watchedSQL + ` AND ` + only + ` ORDER BY g.title_sort, g.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Alert
	for rows.Next() {
		var a Alert
		var expiry string
		if err := rows.Scan(&a.GameID, &a.Title, &a.Kind, &a.Price, &a.Currency, &a.Cut, &a.Shop, &a.URL, &expiry, &a.Regular, &a.Low, &a.LowAt, &a.AltShop, &a.AltPrice); err != nil {
			return nil, err
		}
		if !expired(expiry, now) {
			out = append(out, a)
		}
	}
	return out, rows.Err()
}

// ---------------- messages ----------------

// String formats the amount with a currency symbol when it is a common one.
func (m Money) String() string {
	s := fmt.Sprintf("%d.%02d", m.Cents/100, m.Cents%100)
	switch m.Currency {
	case "EUR":
		return "€" + s
	case "USD":
		return "$" + s
	case "GBP":
		return "£" + s
	}
	return s + " " + m.Currency
}

// Telegram HTML: only <b>, <s>, <i> and <a href> are used, and all text goes through esc.
func esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// href is a link for an <a> tag, or "" when the address is not a plain http(s) one.
func href(u string) string {
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return ""
	}
	u = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1 // no control characters in an address
		}
		return r
	}, u)
	return esc(strings.NewReplacer(`"`, "%22", " ", "%20").Replace(u))
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func kindEmoji(kind string) string {
	if kind == KindHistorical {
		return "🔥"
	}
	return "📉"
}

func kindTitle(kind string) string {
	if kind == KindHistorical {
		return "Historical low"
	}
	return "Lowest in 2 years"
}

// day formats a stored time as "12 Mar 2025" ("" when it cannot be read).
func day(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return ""
	}
	return t.Format("2 Jan 2006")
}

// priceLine: "€4.99  €19.99  −75% at Steam" (the regular price struck through).
func (a Alert) priceLine() string {
	s := "<b>" + esc(Money{a.Price, a.Currency}.String()) + "</b>"
	if a.Regular > a.Price {
		s += "  <s>" + esc(Money{a.Regular, a.Currency}.String()) + "</s>"
	}
	if a.Cut > 0 {
		s += fmt.Sprintf("  −%d%%", a.Cut)
	}
	if a.Shop != "" {
		s += " at " + esc(clip(a.Shop, 60))
	}
	if a.AltShop != "" && a.AltPrice > 0 && a.AltPrice < a.Price {
		s += " <i>(" + esc(Money{a.AltPrice, a.Currency}.String()) + " at " + esc(clip(a.AltShop, 60)) + ")</i>"
	}
	return s
}

// lowLine tells the low to compare with: before a historical low, the one it beats; for a two-year low, the historical one.
func (a Alert) lowLine() string {
	if a.Low <= 0 {
		return ""
	}
	label := "Historical low"
	if a.Kind == KindHistorical {
		if a.Low <= a.Price {
			return ""
		}
		label = "Lowest ever before"
	}
	s := label + ": " + esc(Money{a.Low, a.Currency}.String())
	if d := day(a.LowAt); d != "" {
		s += " (" + d + ")"
	}
	return s
}

// previewURL: a wishlist game's Steam page, whose art Telegram shows as a large preview.
func (a Alert) previewURL() string {
	if a.AppID > 0 {
		return fmt.Sprintf("https://store.steampowered.com/app/%d/", a.AppID)
	}
	return ""
}

// html is the message of one alert.
func (a Alert) html() string {
	head := kindEmoji(a.Kind) + " <b>" + kindTitle(a.Kind) + "</b>"
	if a.AppID > 0 {
		head += "  ·  💙 Wishlist"
	}
	lines := []string{head, "<b>" + esc(clip(a.Title, 200)) + "</b>", a.priceLine()}
	if l := a.lowLine(); l != "" {
		lines = append(lines, l)
	}
	if h := href(a.URL); h != "" {
		lines = append(lines, `<a href="`+h+`">View deal</a>`)
	}
	return strings.Join(lines, "\n")
}

// entry is one game of a list, on two lines: the kind and the title linked to the deal, then the price line (price,
// struck regular price, cut and shop), the same as in a single alert.
func (a Alert) entry() string {
	t := "<b>" + esc(clip(a.Title, 100)) + "</b>"
	if h := href(a.URL); h != "" {
		t = `<a href="` + h + `">` + t + `</a>`
	}
	return kindEmoji(a.Kind) + " " + t + "\n" + a.priceLine()
}

// listHeadings are the sections of a list: library games first, then the wishlist.
var listHeadings = [2]string{"📚 <b>Your library</b>", "💙 <b>Your wishlist</b>"}

func section(a Alert) int {
	if a.AppID > 0 {
		return 1
	}
	return 0
}

// TestMessage is the text sent by the "send a test" button: it says the bot works and shows what an alert looks like.
func TestMessage() string {
	example := Alert{Title: "Example Game", Kind: KindHistorical, Price: 499, Currency: "EUR", Cut: 75, Shop: "Steam", Regular: 1999, Low: 599, LowAt: "2025-03-12T00:00:00Z"}
	return "✅ <b>DeltaBacklog is connected</b>\nPrice alerts will arrive here when a game hits its historical low or its lowest price in 2 years.\n\n<i>Example alert:</i>\n\n" + example.html()
}

// message is one text for Telegram and the games it tells about.
type message struct {
	text    string
	preview string  // address for a large link preview ("" = none)
	ids     []int64 // library games
	wish    []int64 // Steam app ids of wishlist games
}

func (m *message) add(a Alert) {
	if a.AppID > 0 {
		m.wish = append(m.wish, a.AppID)
	} else {
		m.ids = append(m.ids, a.GameID)
	}
}

// utf16Len is how Telegram counts the length of a text (its limit is 4096 units).
func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// listLimit keeps a list well under Telegram's 4096 UTF-16 units.
const listLimit = 3900

// messageGroups turns alerts into messages: one per game, or a single list when there are more than three. A list adds
// whole entries (never a cut link) until the limit and then says how many more there are.
func messageGroups(alerts []Alert) []message {
	if len(alerts) == 0 {
		return nil
	}
	if len(alerts) <= maxSingles {
		out := make([]message, len(alerts))
		for i, a := range alerts {
			out[i] = message{text: a.html(), preview: a.previewURL()}
			out[i].add(a)
		}
		return out
	}
	// Library games first, then the wishlist, each under its heading, with a blank line between games.
	ordered := make([]Alert, 0, len(alerts))
	for s := range listHeadings {
		for _, a := range alerts {
			if section(a) == s {
				ordered = append(ordered, a)
			}
		}
	}
	m := message{text: fmt.Sprintf("🔔 <b>%d price alerts</b>\n🔥 historical low  ·  📉 lowest in 2 years", len(alerts))}
	current := -1
	for i, a := range ordered {
		item := ""
		if s := section(a); s != current {
			item, current = "\n\n"+listHeadings[s], s
		}
		item += "\n\n" + a.entry()
		if utf16Len(m.text)+utf16Len(item) > listLimit {
			m.text += fmt.Sprintf("\n\n…and %d more: open Deals in the app", len(ordered)-i)
			for _, rest := range ordered[i:] {
				m.add(rest)
			}
			return []message{m}
		}
		m.text += item
		m.add(a)
	}
	return []message{m}
}

// Messages is the text of each message messageGroups makes.
func Messages(alerts []Alert) []string {
	var out []string
	for _, m := range messageGroups(alerts) {
		out = append(out, m.text)
	}
	return out
}
