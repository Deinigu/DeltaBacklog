// Command demo-data builds a small demo library (about 40 well-known games, no personal data), for screenshots
// and for trying the app out.
//
//	go run ./docs/tools/demo-data -data /tmp/demo
//	LISTEN_ADDR=127.0.0.1:18100 DATA_DIR=/tmp/demo go run ./cmd/deltabacklog
//
// Every game gets a generated placeholder cover (a gradient with the title), so it works offline and the
// repository carries no artwork. When IGDB / SteamGridDB keys are available (in the environment, or in the file
// given with -env) the real covers are downloaded into the data directory through the same lookups the app uses,
// for illustration in screenshots; they stay in that throwaway directory and are never committed.
// It refuses to write into a data directory that already has a database.
package main

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/jpeg"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Deinigu/DeltaBacklog/internal/covers"
	"github.com/Deinigu/DeltaBacklog/internal/db"
	"github.com/Deinigu/DeltaBacklog/internal/meta"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

type game struct {
	title, status, ownership, series, dev string
	year                                  int
	platforms, genres, themes             string // comma separated
	plays                                 string // "2021,2023", "childhood", "always"
	vr, fav, completed                    bool
	notes                                 string
}

// Order matters: it is the manual queue order.
var games = []game{
	{"Outer Wilds", "playing", "Owned", "", "Mobius Digital", 2019, "PC, PS4", "Adventure, Puzzle", "Open world, Science fiction", "2025,2026", false, true, false, "Do not read anything about it first."},
	{"Hades", "playing", "Owned", "", "Supergiant Games", 2020, "PC, Switch", "Roguelike, Hack and slash", "Fantasy", "2024,2025", false, true, false, ""},
	{"Stardew Valley", "playing_evergreen", "Owned", "", "ConcernedApe", 2016, "PC, Switch", "Simulator, RPG", "Farming, Fantasy", "2019,2021,2024", false, true, false, "Cozy autumn game."},
	{"Hollow Knight", "up_next", "Borrowed", "", "Team Cherry", 2017, "PC, Switch", "Metroidvania, Platform", "Fantasy, Dark", "", false, false, false, ""},
	{"Disco Elysium", "up_next", "Borrowed", "", "ZA/UM", 2019, "PC", "RPG, Adventure", "Mystery, Drama", "", false, false, false, ""},
	{"Celeste", "up_next", "Family share", "", "Maddy Makes Games", 2018, "PC, Switch", "Platform, Indie", "Drama", "", false, false, false, ""},
	{"Return of the Obra Dinn", "up_next", "Owned", "", "Lucas Pope", 2018, "PC", "Puzzle, Adventure", "Mystery, Historical", "", false, false, false, ""},
	{"Baldur's Gate 3", "backlog", "Nope", "Baldur's Gate", "Larian Studios", 2023, "PC", "RPG, Strategy", "Fantasy", "", false, false, false, "Wait for a quiet month."},
	{"Elden Ring", "backlog", "Borrowed", "Souls", "FromSoftware", 2022, "PC, PS5", "RPG, Hack and slash", "Fantasy, Open world", "", false, false, false, ""},
	{"Cyberpunk 2077", "backlog", "Nope", "", "CD Projekt Red", 2020, "PC", "RPG, Shooter", "Science fiction, Open world", "", false, false, false, ""},
	{"Death Stranding", "backlog", "Free to play", "", "Kojima Productions", 2019, "PC, PS4", "Adventure", "Science fiction, Open world", "", false, false, false, ""},
	{"Subnautica", "backlog", "Family share", "Subnautica", "Unknown Worlds", 2018, "PC", "Adventure, Simulator", "Survival, Open world", "", false, false, false, ""},
	{"Pentiment", "backlog", "Family share", "", "Obsidian Entertainment", 2022, "PC", "Adventure, RPG", "Historical, Mystery", "", false, false, false, ""},
	{"Slay the Spire", "evergreen", "Owned", "", "Mega Crit", 2019, "PC, Switch", "Card game, Roguelike", "Fantasy", "2020,2022,2024", false, false, false, ""},
	{"Rocket League", "evergreen", "Free to play", "", "Psyonix", 2015, "PC", "Sport, Racing", "Sports", "2017,2018,2019", false, false, false, ""},
	{"Tetris Effect", "evergreen", "Owned", "", "Monstars", 2018, "PS4, PC", "Puzzle", "Abstract", "always", false, false, false, ""},
	{"Super Mario Odyssey", "finished", "Owned", "Super Mario", "Nintendo EPD", 2017, "Switch", "Platform, Adventure", "Fantasy", "2018", false, true, true, ""},
	{"The Legend of Zelda: Breath of the Wild", "finished", "Owned", "The Legend of Zelda", "Nintendo EPD", 2017, "Switch", "Adventure, RPG", "Fantasy, Open world", "2019,2020", false, true, false, ""},
	{"The Legend of Zelda: Ocarina of Time", "finished", "Borrowed", "The Legend of Zelda", "Nintendo EAD", 1998, "N64", "Adventure", "Fantasy", "childhood", false, true, false, ""},
	{"Portal 2", "finished", "Owned", "Portal", "Valve", 2011, "PC", "Puzzle, Platform", "Science fiction", "2012,2022", false, true, false, ""},
	{"Portal", "finished", "Owned", "Portal", "Valve", 2007, "PC", "Puzzle, Platform", "Science fiction", "2010", false, false, false, ""},
	{"Half-Life: Alyx", "finished", "Owned", "Half-Life", "Valve", 2020, "PC", "Shooter, Adventure", "Science fiction", "2021", true, false, false, ""},
	{"Beat Saber", "evergreen", "Owned", "", "Beat Games", 2019, "PC, Quest", "Rhythm, Music", "Music", "2021,2022", true, false, false, ""},
	{"Phoenix Wright: Ace Attorney", "finished", "Owned", "Ace Attorney", "Capcom", 2001, "DS, Switch", "Adventure, Visual novel", "Mystery, Legal", "2022", false, false, false, ""},
	{"Phoenix Wright: Ace Attorney - Justice for All", "finished", "Owned", "Ace Attorney", "Capcom", 2002, "DS, Switch", "Adventure, Visual novel", "Mystery, Legal", "2022", false, false, false, ""},
	{"Phoenix Wright: Ace Attorney - Trials and Tribulations", "playing", "Owned", "Ace Attorney", "Capcom", 2004, "DS, Switch", "Adventure, Visual novel", "Mystery, Legal", "2026", false, false, false, ""},
	{"Apollo Justice: Ace Attorney", "backlog", "Owned", "Ace Attorney", "Capcom", 2007, "DS, Switch", "Adventure, Visual novel", "Mystery, Legal", "", false, false, false, ""},
	{"Dark Souls", "finished", "Owned", "Souls", "FromSoftware", 2011, "PC", "RPG, Hack and slash", "Fantasy, Dark", "2016,2017", false, false, true, ""},
	{"Dark Souls III", "dropped", "Owned", "Souls", "FromSoftware", 2016, "PC", "RPG, Hack and slash", "Fantasy, Dark", "2018", false, false, false, "Stuck at the Dancer."},
	{"Bloodborne", "hold", "Owned", "Souls", "FromSoftware", 2015, "PS4", "RPG, Hack and slash", "Horror, Dark", "2021", false, false, false, ""},
	{"The Witcher 3: Wild Hunt", "finished", "Owned", "The Witcher", "CD Projekt Red", 2015, "PC", "RPG", "Fantasy, Open world", "2017,2023", false, true, false, ""},
	{"Red Dead Redemption 2", "hold", "Owned", "Red Dead", "Rockstar Games", 2018, "PC", "Adventure, Shooter", "Western, Open world", "2020", false, false, false, ""},
	{"Minecraft", "evergreen", "Owned", "", "Mojang Studios", 2011, "PC, Switch", "Sandbox, Survival", "Open world", "childhood,2013,2020", false, false, false, "Played with the family."},
	{"Among Us", "evergreen", "Free to play", "", "Innersloth", 2018, "PC, Android", "Strategy, Party", "Social deduction", "2020", false, false, false, ""},
	{"Fall Guys", "dropped", "Free to play", "", "Mediatonic", 2020, "PC", "Platform, Party", "Comedy", "2020", false, false, false, ""},
	{"Civilization VI", "hold", "Owned", "Civilization", "Firaxis Games", 2016, "PC, Switch", "Strategy, 4X", "Historical", "2018,2019", false, false, false, ""},
	{"Fortnite", "not_interested", "Free to play", "", "Epic Games", 2017, "PC", "Shooter, Battle royale", "Survival", "", false, false, false, ""},
	{"Pokémon Red", "finished", "Borrowed", "Pokémon", "Game Freak", 1996, "Game Boy", "RPG", "Fantasy", "childhood", false, true, false, ""},
	{"Pokémon Legends: Arceus", "dropped", "Owned", "Pokémon", "Game Freak", 2022, "Switch", "RPG", "Fantasy, Open world", "2022", false, false, false, ""},
	{"Undertale", "finished", "Owned", "", "Toby Fox", 2015, "PC, Switch", "RPG, Indie", "Comedy, Fantasy", "2016", false, true, true, ""},
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func main() {
	dataDir := flag.String("data", "./demo-data", "data directory to create (app.db and covers/)")
	envFile := flag.String("env", "", "a .env file with IGDB_CLIENT_ID, IGDB_CLIENT_SECRET and STEAMGRIDDB_API_KEY, to download real covers")
	fakeIGDB := flag.Bool("fake-igdb", false, "fill the series and similar-games caches with made-up games (for the browser smoke test; no IGDB needed)")
	flag.Parse()
	if *envFile != "" {
		loadEnv(*envFile)
	}
	dbPath := filepath.Join(*dataDir, "app.db")
	if _, err := os.Stat(dbPath); err == nil {
		log.Fatalf("%s already exists; refusing to touch it (choose an empty directory)", dbPath)
	}
	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		log.Fatal(err)
	}
	d, err := db.Open(dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer d.Close()

	tx, err := d.Begin()
	if err != nil {
		log.Fatal(err)
	}
	defer tx.Rollback()
	must := func(err error) {
		if err != nil {
			log.Fatal(err)
		}
	}
	ids := make([]int64, len(games))
	for i, g := range games {
		var statusID int64
		must(tx.QueryRow("SELECT id FROM status WHERE code = ?", g.status).Scan(&statusID))
		var own, series, dev any
		if g.ownership != "" {
			own, err = db.GetOrCreate(tx, "ownership", g.ownership)
			must(err)
		}
		if g.series != "" {
			series, err = db.GetOrCreate(tx, "series", g.series)
			must(err)
		}
		if g.dev != "" {
			dev, err = db.GetOrCreate(tx, "company", g.dev)
			must(err)
		}
		res, err := tx.Exec(`INSERT INTO game (title, title_sort, status_id, ownership_id, series_id, developer_id, release_year,
			vr, favorite, completed, notes, queue_pos, added_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?, strftime('%Y-%m-%dT%H:%M:%SZ','now','-'||?||' days'), strftime('%Y-%m-%dT%H:%M:%SZ','now'))`,
			g.title, db.TitleSort(g.title), statusID, own, series, dev, nullYear(g.year), b2i(g.vr), b2i(g.fav), b2i(g.completed), g.notes, i+1, 400-i*8)
		must(err)
		id, _ := res.LastInsertId()
		ids[i] = id
		for _, l := range []struct{ table, junction, fk, list string }{
			{"platform", "game_platform", "platform_id", g.platforms},
			{"genre", "game_genre", "genre_id", g.genres},
			{"theme", "game_theme", "theme_id", g.themes},
		} {
			for _, name := range split(l.list) {
				if l.table == "theme" {
					name = db.NormalizeTheme(name)
				}
				nid, err := db.GetOrCreate(tx, l.table, name)
				must(err)
				_, err = tx.Exec("INSERT OR IGNORE INTO "+l.junction+"(game_id, "+l.fk+") VALUES (?,?)", id, nid)
				must(err)
			}
		}
		for _, p := range split(g.plays) {
			switch p {
			case "childhood", "always":
				_, err = tx.Exec("INSERT INTO play(game_id, period) VALUES (?,?)", id, p)
			default:
				var y int
				fmt.Sscanf(p, "%d", &y)
				_, err = tx.Exec("INSERT INTO play(game_id, year) VALUES (?,?)", id, y)
			}
			must(err)
		}
		must(db.IndexGame(tx, id))
	}
	// Times to beat (minutes) for some games, from the three possible sources, so the drawer's block, the Short game
	// filter and the backlog hours have something to show. The numbers are rounded, made up for the demo.
	for _, t := range []struct {
		game    string
		h, n, c int
		source  string
	}{
		{"Hollow Knight", 1620, 2500, 3940, "hltb"},
		{"Celeste", 480, 600, 1500, "hltb"},
		{"Return of the Obra Dinn", 480, 600, 720, "igdb"},
		{"Disco Elysium", 1800, 2400, 3000, "igdb"},
		{"Baldur's Gate 3", 4200, 5100, 7500, "igdb"},
		{"Elden Ring", 3600, 5700, 8100, "igdb"},
		{"Portal", 180, 320, 630, "hltb"},
		{"Outer Wilds", 900, 1100, 1500, "manual"},
		{"Slay the Spire", 0, 1200, 0, "manual"},
		{"Pentiment", 960, 1200, 0, "igdb"},
	} {
		_, err := tx.Exec(`UPDATE game SET time_to_beat_hastily = nullif(?, 0), time_to_beat_normally = nullif(?, 0),
			time_to_beat_completely = nullif(?, 0), time_to_beat_src = ? WHERE title = ?`, t.h, t.n, t.c, t.source, t.game)
		must(err)
	}
	// Every other game gets a made-up usual time (5 to 27 hours), so the Stats page has enough to add up; the endless
	// multiplayer games are left without one on purpose, like in a real library, and a finished game and a Backlog game too, so the Stats page shows how partial an estimate looks (it says how many games it could not count).
	_, err = tx.Exec(`UPDATE game SET time_to_beat_normally = 300 + (id * 37 % 45) * 30, time_to_beat_src = 'igdb'
		WHERE time_to_beat_normally IS NULL AND time_to_beat_hastily IS NULL AND time_to_beat_completely IS NULL
		AND title NOT IN ('Fortnite', 'Among Us', 'Fall Guys', 'Rocket League', 'Beat Saber', 'Minecraft', 'Tetris Effect', 'Undertale', 'Apollo Justice: Ace Attorney')`)
	must(err)
	// Two games waiting in the "Link IGDB" review screen (made-up ids), so that screen has something to show.
	for _, c := range []struct {
		game     string
		igdb     int
		name     string
		year     int
		score    int
		platform string
	}{
		{"Pentiment", 900001, "Pentiment", 2022, 82, "PC, Xbox Series X|S, PlayStation 5"},
		{"Subnautica", 900002, "Subnautica: Below Zero", 2021, 64, "PC, Nintendo Switch"},
	} {
		_, err := tx.Exec(`INSERT INTO sync_candidate(game_id, igdb_id, name, year, score, platforms, slug)
			SELECT id, ?, ?, ?, ?, ?, ? FROM game WHERE title = ?`, c.igdb, c.name, c.year, c.score, c.platform,
			strings.ToLower(strings.ReplaceAll(c.name, " ", "-")), c.game)
		must(err)
		// The review queue lists games the sync has already searched.
		_, err = tx.Exec("UPDATE game SET igdb_checked_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE title = ?", c.game)
		must(err)
	}
	// Made-up prices for the Deals page (nothing is read from IsThereAnyDeal): cents of EUR. Hollow Knight sits at its
	// historical low (an alert), Celeste near it, Subnautica at its two-year low (an alert); Baldur's Gate 3 has no deal; Cyberpunk has no match; Pentiment waits; Elden Ring is hidden.
	// Only games that are not owned and not played are on Deals, so these are Borrowed, Family share or Nope (Pirated games are not listed).
	for _, f := range []struct {
		game, shop       string
		price, regular   int
		cut, low         int
		lowShop, lowDate string
	}{
		{"Hollow Knight", "Steam", 749, 1499, 50, 749, "Fanatical", "2025-06-26T17:00:00Z"},
		{"Disco Elysium", "GOG", 1499, 3999, 63, 999, "Humble Store", "2024-11-28T18:00:00Z"},
		{"Celeste", "Steam", 499, 1999, 75, 459, "GOG", "2025-03-12T09:00:00Z"},
		{"Baldur's Gate 3", "Steam", 5999, 5999, 0, 4799, "GreenManGaming", "2025-07-03T16:00:00Z"},
		{"Elden Ring", "Steam", 3999, 5999, 33, 2999, "Steam", "2025-11-27T18:00:00Z"},
		{"Subnautica", "Epic Game Store", 1049, 2999, 65, 749, "Steam", "2024-06-27T17:00:00Z"},
		{"Pentiment", "", 0, 0, 0, 0, "", ""},
	} {
		var gid int64
		must(tx.QueryRow("SELECT id FROM game WHERE title = ?", f.game).Scan(&gid))
		_, err := tx.Exec(`INSERT INTO deal_match(game_id, itad_id, itad_title, itad_slug, source) VALUES (?, ?, ?, '', 'title')`, gid, "demo-"+strconv.FormatInt(gid, 10), f.game)
		must(err)
		if f.shop == "" {
			continue // matched, no price read yet
		}
		_, err = tx.Exec(`INSERT INTO deal_price(game_id, currency, cur_shop, cur_price, cur_regular, cur_cut, cur_url, low_price, low_shop, low_at, fetched_at)
			VALUES (?, 'EUR', ?, ?, ?, ?, 'https://example.org/deal', ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%SZ','now'))`, gid, f.shop, f.price, f.regular, f.cut, f.low, f.lowShop, f.lowDate)
		must(err)
	}
	// Price alerts (already seen): Hollow Knight is at its historical low, Subnautica at its lowest price in 2 years.
	_, err = tx.Exec(`UPDATE deal_price SET low2y_price = 1049, low2y_checked_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE game_id = (SELECT id FROM game WHERE title = 'Subnautica')`)
	must(err)
	for game, kind := range map[string]string{"Hollow Knight": "historical", "Subnautica": "two_year"} {
		_, err = tx.Exec(`INSERT INTO deal_alert(game_id, last_alert_price, last_alert_kind, last_alert_at, seen)
			SELECT g.id, p.cur_price, ?, strftime('%Y-%m-%dT%H:%M:%SZ','now'), 1 FROM game g JOIN deal_price p ON p.game_id = g.id WHERE g.title = ?`, kind, game)
		must(err)
	}
	_, err = tx.Exec(`INSERT INTO deal_hidden(game_id, hidden_at) SELECT id, strftime('%Y-%m-%dT%H:%M:%SZ','now') FROM game WHERE title = 'Elden Ring'`)
	must(err)
	for _, g := range []string{"Cyberpunk 2077"} {
		_, err := tx.Exec(`INSERT INTO deal_match(game_id, source) SELECT id, 'title' FROM game WHERE title = ?`, g)
		must(err)
	}
	// Made-up Steam wishlist for the Wishlist section of Deals (no Steam account is read). Return of the Obra Dinn is also an
	// Owned library game, so its row is tagged In library; the others are not library games. Dave the Diver
	// sits at its historical low (an alert), Cuphead is near it, Blasphemous has no price yet, Obscure Demo is unknown to ITAD.
	for _, w := range []struct {
		appid                  int64
		title, shop            string
		price, regular, cut    int
		low                    int
		lowShop, lowDate       string
		matched, priced, alert bool
	}{
		{1868140, "Dave the Diver", "Steam", 1199, 1999, 40, 1199, "GOG", "2025-06-26T17:00:00Z", true, true, true},
		{268910, "Cuphead", "Steam", 1349, 2499, 46, 1249, "Humble Store", "2024-12-19T18:00:00Z", true, true, false},
		{1092790, "Inscryption", "GOG", 1999, 1999, 0, 999, "Steam", "2025-03-12T09:00:00Z", true, true, false},
		{1030300, "Hollow Knight: Silksong", "Steam", 1999, 1999, 0, 1999, "Steam", "2025-09-04T16:00:00Z", true, true, false},
		{774361, "Blasphemous", "", 0, 0, 0, 0, "", "", true, false, false},
		{653530, "Return of the Obra Dinn", "Steam", 1399, 1999, 30, 989, "GOG", "2025-06-26T17:00:00Z", true, true, false},
		{3000001, "Obscure Demo", "", 0, 0, 0, 0, "", "", false, false, false},
	} {
		title, itad := w.title, any(nil)
		if w.matched {
			itad = "demo-wish-" + strconv.FormatInt(w.appid, 10)
		} else {
			title = "Steam app " + strconv.FormatInt(w.appid, 10)
		}
		if w.matched { // the picture a real refresh would download from Steam (the demo has no network): a generated one in the same cache folder
			steamDir := filepath.Join(*dataDir, "covers", "steam")
			must(os.MkdirAll(steamDir, 0o755))
			must(os.WriteFile(filepath.Join(steamDir, strconv.FormatInt(w.appid, 10)+".jpg"), cover(w.title), 0o644))
		}
		_, err := tx.Exec(`INSERT INTO wish_item(appid, itad_id, title, added_at, seen_at, matched_at) VALUES (?, ?, ?, '2025-05-01T10:00:00Z',
			strftime('%Y-%m-%dT%H:%M:%SZ','now'), strftime('%Y-%m-%dT%H:%M:%SZ','now'))`, w.appid, itad, title)
		must(err)
		if !w.priced {
			continue
		}
		_, err = tx.Exec(`INSERT INTO wish_price(appid, currency, cur_shop, cur_price, cur_regular, cur_cut, cur_url, low_price, low_shop, low_at, fetched_at)
			VALUES (?, 'EUR', ?, ?, ?, ?, 'https://example.org/deal', ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%SZ','now'))`, w.appid, w.shop, w.price, w.regular, w.cut, w.low, w.lowShop, w.lowDate)
		must(err)
		if w.alert {
			_, err = tx.Exec(`UPDATE wish_item SET last_alert_price = ?, last_alert_kind = 'historical', last_alert_at = strftime('%Y-%m-%dT%H:%M:%SZ','now'), seen = 1 WHERE appid = ?`, w.price, w.appid)
			must(err)
		}
	}
	// Preferred stores: a few games show a clearly cheaper offer at a lower-ranked shop (the hint under the price).
	_, err = tx.Exec(`UPDATE deal_price SET alt_shop = 'Epic Game Store', alt_price = max(cur_price * 7 / 10, coalesce(low_price, 0)), alt_url = 'https://example.org/deal'
		WHERE game_id IN (SELECT game_id FROM deal_price WHERE cur_price > 500 AND cur_shop <> 'Epic Game Store'
			AND max(cur_price * 7 / 10, coalesce(low_price, 0)) * 100 < cur_price * 85 AND game_id NOT IN (SELECT game_id FROM deal_alert) ORDER BY game_id LIMIT 3)`)
	must(err)
	_, err = tx.Exec(`UPDATE wish_price SET alt_shop = 'GOG', alt_price = max(cur_price * 7 / 10, coalesce(low_price, 0)), alt_url = 'https://example.org/deal'
		WHERE appid IN (SELECT appid FROM wish_price WHERE cur_price > 500 AND cur_shop <> 'GOG' AND max(cur_price * 7 / 10, coalesce(low_price, 0)) * 100 < cur_price * 85 ORDER BY appid LIMIT 1)`)
	must(err)
	must(tx.Commit())
	if *fakeIGDB {
		seedFakeIGDB(d)
	}

	for i, g := range games {
		name, err := covers.Save(bytes.NewReader(cover(g.title)), filepath.Join(*dataDir, "covers"), ids[i])
		must(err)
		_, err = d.Exec("UPDATE game SET cover_file = ?, cover_updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id = ?", name, ids[i])
		must(err)
	}
	real := 0
	mc := meta.New(meta.Config{
		IGDBClientID:     os.Getenv("IGDB_CLIENT_ID"),
		IGDBClientSecret: os.Getenv("IGDB_CLIENT_SECRET"),
		SteamGridDBKey:   os.Getenv("STEAMGRIDDB_API_KEY"),
	})
	if igdb, sgdb := mc.Configured(); igdb || sgdb {
		for i, g := range games {
			url := realCover(mc, g.title, igdb, sgdb)
			if url == "" {
				log.Printf("no real cover found for %s; keeping the placeholder", g.title)
				continue
			}
			// The same download (size guard, resize to JPEG) as the app's own cover change.
			if _, err := covers.FetchStrict(url, filepath.Join(*dataDir, "covers"), ids[i]); err != nil {
				log.Printf("cover for %s: %v; keeping the placeholder", g.title, err)
				continue
			}
			real++
		}
	}
	// With IGDB keys, link the games whose title IGDB knows exactly (the two games of the review queue above stay
	// unlinked). The rankings' posters then come from the right IGDB cover instead of a fuzzy SteamGridDB match
	// ("Baldur's Gate 3" found "Baldur's Gate Toolkit").
	igdbName := map[string]string{"Baldur's Gate 3": "Baldur's Gate III"} // IGDB's own spelling
	// IGDB files the DS Phoenix Wright games under other entries than the title search finds (the DS ones are "expanded
	// games" next to the Japanese originals and the 2013 remasters): link them by id, as the Series page needs them.
	pinned := map[string]int64{"Phoenix Wright: Ace Attorney": 1426, "Phoenix Wright: Ace Attorney - Justice for All": 1427, "Phoenix Wright: Ace Attorney - Trials and Tribulations": 1428}
	if igdb, _ := mc.Configured(); igdb {
		for i, g := range games {
			if g.title == "Pentiment" || g.title == "Subnautica" {
				continue
			}
			if id, ok := pinned[g.title]; ok {
				d.Exec("UPDATE game SET igdb_id = ? WHERE id = ? AND igdb_id IS NULL", id, ids[i])
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			cands, err := mc.SearchIGDB(ctx, g.title)
			cancel()
			if err != nil || len(cands) == 0 {
				continue
			}
			same := func(a, b string) bool { // IGDB writes the typographic apostrophe
				return strings.EqualFold(strings.ReplaceAll(a, "’", "'"), strings.ReplaceAll(b, "’", "'"))
			}
			for _, c := range meta.RankByTitle(cands, g.title) { // exact title AND release year: IGDB has several "Hades"
				if (same(c.Name, g.title) || same(c.Name, igdbName[g.title])) && c.Year == g.year {
					d.Exec("UPDATE game SET igdb_id = ? WHERE id = ? AND igdb_id IS NULL", c.IGDBID, ids[i]) // an id used twice is skipped
					break
				}
			}
		}
	}
	fmt.Printf("demo library with %d games written to %s (%d real covers, %d placeholders)\n", len(games), *dataDir, real, len(games)-real)
}

// realCover returns the URL of a cover for the title: a wide SteamGridDB grid (the shape the library's cards use)
// when possible, otherwise an IGDB picture. Empty when nothing is found.
func realCover(mc *meta.Client, title string, igdb, sgdb bool) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if sgdb {
		if opts, err := mc.SearchCovers(ctx, title); err == nil && len(opts) > 0 {
			return opts[0].URL
		}
	}
	if igdb {
		if opts, err := mc.IGDBImages(ctx, 0, title); err == nil && len(opts) > 0 {
			return opts[0].URL
		}
	}
	return ""
}

// loadEnv reads KEY=VALUE lines into the environment (variables that are already set win).
func loadEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if ok && k != "" && os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// cover draws a 300x450 gradient from two colours derived from the title, with the title in large letters
// (drawn small with a bitmap font, then enlarged 2x, centred, because cards crop covers to a wide strip).
func cover(title string) []byte {
	h := fnv.New32a()
	h.Write([]byte(title))
	s := h.Sum32()
	c1 := color.RGBA{uint8(40 + s&0x7f), uint8(40 + (s>>8)&0x7f), uint8(60 + (s>>16)&0x7f), 255}
	c2 := color.RGBA{uint8(20 + (s>>24)&0x5f), uint8(30 + (s>>4)&0x6f), uint8(40 + (s>>12)&0x7f), 255}
	const w, hgt = 300, 450
	img := image.NewRGBA(image.Rect(0, 0, w, hgt))
	for y := 0; y < hgt; y++ {
		t := float64(y) / hgt
		row := color.RGBA{lerp(c1.R, c2.R, t), lerp(c1.G, c2.G, t), lerp(c1.B, c2.B, t), 255}
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, row)
		}
	}
	small := image.NewRGBA(image.Rect(0, 0, w/2, hgt/2))
	var lines []string
	cur := ""
	for _, wd := range strings.Fields(title) {
		switch {
		case cur == "":
			cur = wd
		case len(cur)+1+len(wd) > 17:
			lines = append(lines, cur)
			cur = wd
		default:
			cur += " " + wd
		}
	}
	lines = append(lines, cur)
	if len(lines) > 4 {
		lines = lines[:4]
	}
	dr := &font.Drawer{Dst: small, Src: image.White, Face: basicfont.Face7x13}
	y := hgt/4 - len(lines)*15/2 + 12
	for _, ln := range lines {
		r := []rune(ln)
		if len(r) > 20 {
			r = r[:20]
		}
		dr.Dot = fixed.P((w/2-len(r)*7)/2, y)
		dr.DrawString(string(r))
		y += 15
	}
	for yy := 0; yy < hgt; yy++ {
		for xx := 0; xx < w; xx++ {
			if _, _, _, a := small.At(xx/2, yy/2).RGBA(); a > 0 {
				img.SetRGBA(xx, yy, color.RGBA{255, 255, 255, 255})
			}
		}
	}
	var buf bytes.Buffer
	jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	return buf.Bytes()
}

func lerp(a, b uint8, t float64) uint8 { return uint8(float64(a) + (float64(b)-float64(a))*t) }

// nullYear stores an unknown release year (0) as NULL.
func nullYear(y int) any {
	if y == 0 {
		return nil
	}
	return y
}
