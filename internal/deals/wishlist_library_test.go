package deals

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"
)

func exec(t *testing.T, d interface {
	Exec(string, ...any) (sql.Result, error)
}, q string, args ...any) {
	t.Helper()
	if _, err := d.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// Every game on the Steam wishlist is in its section, whatever the library says about it, and none of them is in the
// library part. A game that leaves the wishlist is a library game again.
func TestWishlistWinsOverTheLibrary(t *testing.T) {
	steam := func(app string) string { return "https://store.steampowered.com/app/" + app + "/X/" }
	d := newDB(t)
	src := wishSource()
	wl := &fakeWish{entries: entries(10, 20, 30, 40)}
	ctx := context.Background()
	if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	addGame(t, d, 1, "Owned On GOG", "up_next", steam("10"))
	exec(t, d, `INSERT OR IGNORE INTO ownership(name) VALUES ('Owned')`)
	exec(t, d, `UPDATE game SET ownership_id = (SELECT id FROM ownership WHERE name = 'Owned') WHERE id = 1`)
	addGame(t, d, 2, "Not Owned", "backlog", steam("20"))
	addGame(t, d, 3, "Hidden In The Library", "backlog", steam("30"))
	if err := SetHidden(d, 3, true); err != nil {
		t.Fatal(err)
	}
	addGame(t, d, 4, "Finished", "finished", steam("40"))
	addGame(t, d, 5, "Not Wished", "backlog", "")

	got := wishRowsOf(t, d)
	if len(got) != 4 || got[10].GameID != 1 || got[20].GameID != 2 || got[30].GameID != 3 || got[40].GameID != 4 {
		t.Fatalf("all four on the wishlist, tagged: %+v", got)
	}
	l, err := Load(d, true)
	if err != nil || len(l.Wish.Items) != 4 || len(l.Wish.Hidden) != 0 {
		t.Fatalf("hiding the library game does not hide the wishlist game: %+v %v", l.Wish, err)
	}
	if !slices.Equal(l.Watched, []int64{5}) || len(l.Hidden) != 0 {
		t.Fatalf("library part: watched %v hidden %v", l.Watched, l.Hidden)
	}
	if games, err := watchedGames(d, true); err != nil || len(games) != 1 {
		t.Fatalf("priced as library games: %+v %v", games, err)
	}
	// Without a wishlist set up nothing is left out.
	if l, _ = Load(d, false); !slices.Equal(l.Watched, []int64{2, 5}) || !slices.Equal(l.Hidden, []int64{3}) {
		t.Fatalf("no STEAM_ID: watched %v hidden %v", l.Watched, l.Hidden)
	}

	wl.entries = entries(10)
	if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	if l, _ = Load(d, true); !slices.Equal(l.Watched, []int64{2, 5}) || !slices.Equal(l.Hidden, []int64{3}) {
		t.Fatalf("back in the library part: watched %v hidden %v", l.Watched, l.Hidden)
	}
}

// An alert sent for a library game is not sent again when the game becomes a wishlist game, nor the other way round.
func TestAlertIsNotRepeatedWhenAGameChangesSides(t *testing.T) {
	d, src := alertDB(t) // game 1, "g1" in ITAD
	setPrice(src, "g1", cur(500, 1500, 66), 500)
	src.byApp = map[int64]Game{10: {ID: "g1", Title: "Hollow Knight"}}
	ctx := context.Background()
	sk := &sink{}
	if res, err := CheckWith(ctx, d, src, nil, sk); err != nil || len(res.Alerts) != 1 || res.Alerts[0].GameID != 1 {
		t.Fatalf("library alert: %+v %v", res.Alerts, err)
	}
	wl := &fakeWish{entries: entries(10, 20)}
	for range 2 {
		res, err := CheckWith(ctx, d, src, wl, sk)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range res.Alerts {
			if a.AppID == 10 || a.GameID == 1 {
				t.Fatalf("told twice: %+v", a)
			}
		}
	}
	if got := wishRowsOf(t, d)[10]; got.GameID != 1 || got.Alert == nil || got.Alert.Price != 500 {
		t.Fatalf("the alert stands on the wishlist row: %+v", got)
	}
	// Back to the library, with the wishlist's own later alert.
	exec(t, d, `UPDATE wish_item SET last_alert_price = 400, last_alert_at = ? WHERE appid = 10`, time.Now().UTC().Add(time.Second).Format(timeFmt))
	setPrice(src, "g1", cur(400, 1500, 73), 400)
	wl.entries = entries(20)
	res, err := CheckWith(ctx, d, src, wl, sk)
	if err != nil {
		t.Fatal(err)
	}
	// This run still priced the game as a wishlist game's twin; the next one prices it as a library game.
	res2, err := CheckWith(ctx, d, src, wl, sk)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range append(res.Alerts, res2.Alerts...) {
		if a.GameID == 1 {
			t.Fatalf("told twice: %+v", a)
		}
	}
}

// An alert still waiting for Telegram moves with the game and is sent once; a newly wished game alerts by title match.
func TestPendingAlertMovesToTheWishlist(t *testing.T) {
	d := newDB(t)
	src := wishSource()
	wl := &fakeWish{entries: entries(20)}
	src.prices["w20"] = Overview{Current: cur(500, 2000, 75), Low: &Low{Shop: "GOG", Price: eur(500)}}
	ctx := context.Background()
	if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	addGame(t, d, 7, wishRowsOf(t, d)[20].Title, "finished", "")
	if got := wishRowsOf(t, d); got[20].GameID != 7 {
		t.Fatalf("title match: %+v", got)
	}
	exec(t, d, `INSERT INTO deal_alert(game_id, last_alert_price, last_alert_kind, last_alert_at, seen, pending) VALUES (7, 500, 'historical', ?, 0, 1)`,
		time.Now().UTC().Format(timeFmt))
	sk := &sink{}
	for range 2 {
		if _, err := CheckWith(ctx, d, src, wl, sk); err != nil {
			t.Fatal(err)
		}
	}
	if len(sk.sent) != 1 {
		t.Fatalf("sent once, from the wishlist side: %v", sk.sent)
	}
}

// The app's Refresh (no Check, so no Evaluate) moves a standing library alert to the wishlist row, also for a twin that
// is only recognised once the new entry is matched.
func TestRefreshAloneKeepsTheStandingAlert(t *testing.T) {
	for name, link := range map[string]string{
		"by Steam link": "https://store.steampowered.com/app/10/Hollow_Knight/",
		"by ITAD id":    "",
	} {
		t.Run(name, func(t *testing.T) {
			d, src := alertDB(t) // game 1, "g1" in ITAD
			if link == "" {
				exec(t, d, `DELETE FROM game_link WHERE game_id = 1`)
			} else {
				exec(t, d, `INSERT OR REPLACE INTO game_link(game_id, kind, url) VALUES (1, 'steam', ?)`, link)
			}
			setPrice(src, "g1", cur(500, 1500, 66), 500)
			src.byApp = map[int64]Game{10: {ID: "g1", Title: "Another Spelling"}}
			ctx := context.Background()
			if res, err := Check(ctx, d, src, nil); err != nil || len(res.Alerts) != 1 {
				t.Fatalf("library alert: %+v %v", res.Alerts, err)
			}
			wl := &fakeWish{entries: entries(10)}
			if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
				t.Fatal(err)
			}
			l, err := Load(d, true)
			if err != nil || len(l.Alerts) != 0 || len(l.Wish.Items) != 1 {
				t.Fatalf("%+v %v", l, err)
			}
			it := l.Wish.Items[0]
			if it.GameID != 1 || it.Alert == nil || it.Alert.Price != 500 || it.Alert.Seen || l.Wish.Unseen != 1 {
				t.Fatalf("alert on the wishlist row: %+v %+v unseen %d", it, it.Alert, l.Wish.Unseen)
			}
		})
	}
}

// When Steam sends nothing the stored list is still in use, and so is the move of the alerts.
func TestFailedWishlistReadStillMovesTheAlert(t *testing.T) {
	d := newDB(t)
	src := wishSource()
	wl := &fakeWish{entries: entries(10)}
	ctx := context.Background()
	if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	addGame(t, d, 1, "Twin", "finished", "https://store.steampowered.com/app/10/X/")
	exec(t, d, `INSERT INTO deal_alert(game_id, last_alert_price, last_alert_kind, last_alert_at, seen) VALUES (1, 500, 'historical', ?, 0)`,
		time.Now().UTC().Format(timeFmt))
	wl.err = ErrWishlistEmpty
	if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	if n := wishAlertPrice(t, d, 10); n != 500 {
		t.Fatalf("moved: %d", n)
	}
}

func wishAlertPrice(t *testing.T, d *sql.DB, appid int64) (price int64) {
	t.Helper()
	if err := d.QueryRow(`SELECT coalesce(last_alert_price, 0) FROM wish_item WHERE appid = ?`, appid).Scan(&price); err != nil {
		t.Fatal(err)
	}
	return price
}

// A game that left the wishlist since the last run is priced as a library game in the same run, not shown with the price
// it had before it was wishlisted.
func TestGameLeavingTheWishlistIsPricedInTheSameRun(t *testing.T) {
	d, src := alertDB(t) // game 1, "g1" in ITAD
	exec(t, d, `INSERT OR REPLACE INTO game_link(game_id, kind, url) VALUES (1, 'steam', 'https://store.steampowered.com/app/10/X/')`)
	src.byApp = map[int64]Game{10: {ID: "g1", Title: "Hollow Knight"}}
	setPrice(src, "g1", cur(500, 1500, 66), 500)
	ctx := context.Background()
	if _, err := Refresh(ctx, d, src, Options{}); err != nil {
		t.Fatal(err)
	}
	wl := &fakeWish{entries: entries(10, 20)}
	if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	const old = "2020-01-01T00:00:00Z"
	exec(t, d, `UPDATE deal_price SET fetched_at = ?`, old)
	wl.entries = entries(20)
	start := time.Now().UTC().Format(timeFmt)
	if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	var at string
	if err := d.QueryRow(`SELECT fetched_at FROM deal_price WHERE game_id = 1`).Scan(&at); err != nil || at < start {
		t.Fatalf("price from this run: %s (started %s) %v", at, start, err)
	}
}

// A mute follows the game to the wishlist and back, and turning the alerts on there sticks.
func TestMuteFollowsTheGameBetweenTheParts(t *testing.T) {
	d := newDB(t)
	src := wishSource()
	wl := &fakeWish{entries: entries(10, 20)}
	ctx := context.Background()
	addGame(t, d, 1, "Muted In Library", "backlog", "https://store.steampowered.com/app/10/X/")
	addGame(t, d, 2, "Muted On Wishlist", "backlog", "https://store.steampowered.com/app/20/X/")
	if err := SetMuted(d, 1, true); err != nil {
		t.Fatal(err)
	}
	refresh := func() {
		t.Helper()
		if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	if got := wishRowsOf(t, d); !got[10].Muted || got[20].Muted {
		t.Fatalf("library mute on the wishlist row: %+v", got)
	}
	// Turned on again from the wishlist row: the next run does not mute it back.
	if err := SetWishMuted(d, 10, false); err != nil {
		t.Fatal(err)
	}
	refresh()
	if got := wishRowsOf(t, d); got[10].Muted || count(t, d, `SELECT muted FROM deal_alert WHERE game_id = 1`) != 0 {
		t.Fatalf("stays on: %+v", got[10])
	}
	if err := SetWishMuted(d, 10, true); err != nil {
		t.Fatal(err)
	}
	if err := SetWishMuted(d, 20, true); err != nil {
		t.Fatal(err)
	}
	wl.entries = entries(30)
	refresh()
	l, err := Load(d, true)
	if err != nil || !slices.Equal(l.Muted, []int64{1, 2}) {
		t.Fatalf("muted back in the library: %v %v", l.Muted, err)
	}
}

func count(t *testing.T, d *sql.DB, q string) (n int) {
	t.Helper()
	if err := d.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// With STEAM_ID removed, an alert last sent from the wishlist side is not sent again by the library game, a mute stays,
// and alerts turned on in the library stay on.
func TestRemovingTheWishlistDoesNotRepeatAlerts(t *testing.T) {
	d, src := alertDB(t) // game 1, "g1" in ITAD
	exec(t, d, `INSERT OR REPLACE INTO game_link(game_id, kind, url) VALUES (1, 'steam', 'https://store.steampowered.com/app/10/X/')`)
	src.byApp = map[int64]Game{10: {ID: "g1", Title: "Hollow Knight"}}
	setPrice(src, "g1", cur(500, 1500, 66), 500)
	ctx := context.Background()
	if res, err := CheckWith(ctx, d, src, nil, nil); err != nil || len(res.Alerts) != 1 {
		t.Fatalf("library alert: %+v %v", res.Alerts, err)
	}
	exec(t, d, `UPDATE deal_alert SET last_alert_at = ?`, time.Now().Add(-time.Hour).UTC().Format(timeFmt))
	setPrice(src, "g1", cur(400, 1500, 73), 400)
	wl := &fakeWish{entries: entries(10)}
	if res, err := CheckWith(ctx, d, src, wl, nil); err != nil || len(res.Alerts) != 1 || res.Alerts[0].AppID != 10 {
		t.Fatalf("wishlist alert at the lower price: %+v %v", res.Alerts, err)
	}
	if res, err := CheckWith(ctx, d, src, nil, nil); err != nil || len(res.Alerts) != 0 {
		t.Fatalf("told twice: %+v %v", res.Alerts, err)
	}

	if err := SetWishMuted(d, 10, true); err != nil {
		t.Fatal(err)
	}
	if _, err := Evaluate(d, time.Now(), time.Now(), false); err != nil {
		t.Fatal(err)
	}
	muted := `SELECT muted FROM deal_alert WHERE game_id = 1`
	if count(t, d, muted) != 1 {
		t.Fatal("the wishlist mute did not follow")
	}
	if err := SetMuted(d, 1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := Evaluate(d, time.Now(), time.Now(), false); err != nil {
		t.Fatal(err)
	}
	if count(t, d, muted) != 0 {
		t.Fatal("turned on in the library, muted again")
	}
}

// While Steam cannot be read (an empty or private wishlist too) the stored games are still priced and alerted: the
// library part leaves them out, so nothing else would.
func TestUnreadableWishlistIsStillPricedAndAlerted(t *testing.T) {
	d := newDB(t)
	src := wishSource()
	src.prices["w10"] = Overview{Current: cur(900, 2000, 55), Low: &Low{Shop: "GOG", Price: eur(500)}}
	wl := &fakeWish{entries: entries(10)}
	ctx := context.Background()
	addGame(t, d, 1, "Twin", "backlog", "https://store.steampowered.com/app/10/X/")
	if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	wl.err = ErrWishlistEmpty
	src.prices["w10"] = Overview{Current: cur(500, 2000, 75), Low: &Low{Shop: "GOG", Price: eur(500)}}
	rep, err := Refresh(ctx, d, src, Options{Wishlist: wl})
	if err != nil || rep.WishPriced != 1 || rep.WishNote == "" {
		t.Fatalf("%+v %v", rep, err)
	}
	if n := count(t, d, `SELECT cur_price FROM wish_price WHERE appid = 10`); n != 500 {
		t.Fatalf("new price: %d", n)
	}
	res, err := CheckWith(ctx, d, src, wl, nil)
	if err != nil || len(res.Alerts) != 1 || res.Alerts[0].AppID != 10 {
		t.Fatalf("alert from the wishlist side: %+v %v", res.Alerts, err)
	}
	if res, err = CheckWith(ctx, d, src, wl, nil); err != nil || len(res.Alerts) != 0 {
		t.Fatalf("told once: %+v %v", res.Alerts, err)
	}
}
