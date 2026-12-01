package deals

import (
	"context"
	"testing"
)

// Only the games the library list follows (eligibleSQL, hidden or not) leave the Wishlist section; a library game it does
// not follow stays on it and says which game it is.
func TestWishlistKeepsGamesTheLibraryListDoesNotFollow(t *testing.T) {
	steam := func(app string) string { return "https://store.steampowered.com/app/" + app + "/X/" }
	d := newDB(t)
	src := wishSource()
	wl := &fakeWish{entries: entries(10, 20, 30, 40, 50)}
	if _, err := Refresh(context.Background(), d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	addGame(t, d, 1, "Owned Elsewhere", "up_next", steam("10"))
	for _, q := range []string{
		`INSERT OR IGNORE INTO ownership(name) VALUES ('Owned')`,
		`UPDATE game SET ownership_id = (SELECT id FROM ownership WHERE name = 'Owned') WHERE id = 1`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	addGame(t, d, 2, "Followed", "backlog", steam("20"))
	addGame(t, d, 3, "Followed But Hidden", "backlog", steam("30"))
	if err := SetHidden(d, 3, true); err != nil {
		t.Fatal(err)
	}
	addGame(t, d, 4, "Finished", "finished", steam("40"))
	addGame(t, d, 5, "Played", "backlog", steam("50"))
	if _, err := d.Exec(`INSERT INTO play(game_id, year) VALUES (5, 2024)`); err != nil {
		t.Fatal(err)
	}
	got := wishRowsOf(t, d)
	if len(got) != 3 || got[10].GameID != 1 || got[40].GameID != 4 || got[50].GameID != 5 {
		t.Fatalf("owned, finished and played stay; followed and hidden do not: %+v", got)
	}
	active, err := activeWish(d)
	if err != nil || len(active) != 3 {
		t.Fatalf("priced and alerted: %+v %v", active, err)
	}
}

// Two library games behind one wishlist game: one the library list follows is enough to leave it out.
func TestWishlistTwinFollowedWinsOverAnotherCopy(t *testing.T) {
	d := newDB(t)
	if _, err := Refresh(context.Background(), d, wishSource(), Options{Wishlist: &fakeWish{entries: entries(10)}}); err != nil {
		t.Fatal(err)
	}
	link := "https://store.steampowered.com/app/10/X/"
	addGame(t, d, 1, "First Copy", "finished", link)
	addGame(t, d, 2, "Second Copy", "backlog", link)
	if got := wishRowsOf(t, d); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

// The title still identifies a game with no Steam link and no ITAD match, and one not followed is tagged, not dropped.
func TestWishlistTitleMatchAndAlertForUnfollowedGame(t *testing.T) {
	d := newDB(t)
	src := wishSource()
	src.prices["w20"] = Overview{Current: cur(500, 2000, 75), Low: &Low{Shop: "GOG", Price: eur(500)}}
	wl := &fakeWish{entries: entries(20)}
	ctx := context.Background()
	if _, err := Refresh(ctx, d, src, Options{Wishlist: wl}); err != nil {
		t.Fatal(err)
	}
	title := wishRowsOf(t, d)[20].Title
	addGame(t, d, 7, title, "finished", "")
	if got := wishRowsOf(t, d); got[20].GameID != 7 {
		t.Fatalf("title match: %+v", got)
	}
	sk := &sink{}
	res, err := CheckWith(ctx, d, src, wl, sk)
	if err != nil || len(res.Alerts) != 1 || res.Alerts[0].AppID != 20 || len(sk.sent) != 1 {
		t.Fatalf("alert: %+v %v %v", res.Alerts, err, sk.sent)
	}
}
