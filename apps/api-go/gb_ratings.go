package main

import (
	"cmp"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The Node release identifies modified cartridges by digest, never by title.
var modifiedFC = []string{
	"7ae92851f30ded81a3243dec0ce919e57d2536e9cf8a7a9c571465e5549ff2dc",
	"c5157c106bbbb05a159c8779f25894774b546a3402680f2e6095902cc051f7a0",
	"d6a843a4d158079c6d5fc9afcb63545acbdc918500576a0b01461394ed83beeb",
	"ec453e7e3cc1d49d11d5860ced7f9e1235e2c7d33927bd6073b631754dc08dbb",
	"991824271dae21387caa3d20e6393f0cbf751b901c0b78bc6456b79d5b0d2eff",
	"ac383cd0677d443591a218ef19ac0e480f8b487c80c169f50365ddff86cadc57",
	"095a6bc53c9510e5b2a5b5f0b53834eaa9d9b9851ee288d7fad47f8cfcb4067c",
	"ea4800e86105f7222d57f42adf286dc403c28c831c77fc6eb566ba7c5de8d50a",
	"f781cbf5fa6c45f3e25e31200ad605c78f39be18eb54c46cb44ef1f0b81703af",
	"b9d98c9ad694f0002051853e38fba63ba3f834553feb465a49a6b70c8fdb2c12",
	"6dbd12fa17779b4658e1c261b812231f9b09cee626bd60fdae51007a9d91a2a9",
	"ffc36fcc05bab705dd52d630b4192d509583203a5acd635468b72f520d642820",
}

func validRating(v float64) bool {
	return v >= 1 && v <= 10 && math.Trunc(v*10) == v*10
}

func (g gbLibrary) setRating() M {
	if g.personal {
		gbMissing()
	}
	sha := text(g.Body["sha"])
	v, present := g.Body["rating"]
	score, numeric := v.(float64)
	if !tokenRE.MatchString(sha) || len(g.Body) != 2 || !present || (v != nil && (!numeric || !validRating(score))) {
		fail(422, "GB_INVALID_RATING", "评分须为 1 至 10 分，最多一位小数")
	}
	if slices.Contains(modifiedFC, sha) {
		fail(422, "GB_MODIFIED", "改版游戏不计分")
	}
	// ClientFoundRows counts a matching row even if the score is unchanged.
	n, err := g.exec("UPDATE gb_cartridge SET admin_rating=? WHERE appid=? AND owner_id=? AND sha=?", v, g.AppID, g.owner, sha).RowsAffected()
	must(err)
	if n == 0 {
		gbMissing()
	}
	return M{"ok": true}
}

// Admin lists always rank. Device lists opt in. The SQL order is applied
// before LIMIT so page boundaries reflect the entire compatible library.
func (g gbLibrary) ratingSQL() (columns, order string) {
	admin := "c.admin_rating"
	if g.personal {
		admin = "NULL"
	}
	// All values are fixed hexadecimal constants from the release above.
	hacks := "c.sha IN ('" + strings.Join(modifiedFC, "','") + "')"
	return hacks + " AS is_hack," + admin + " AS admin_rating,nl.player_score,nl.votes",
		"is_hack,COALESCE(" + admin + ",nl.player_score) DESC"
}

func (g gbLibrary) withRatings() string {
	return g.withArtwork() + " LEFT JOIN gb_nintendo_life nl ON nl.sha=c.sha"
}

func addGBRating(item, row M, web bool) {
	// Device clients expect an explicit null for unrated games; web omits it.
	if !web {
		item["nintendoLifeRating"] = nil
	}
	if num(row["is_hack"]) != 0 {
		item["romHack"] = true
		return
	}
	if row["admin_rating"] != nil {
		item["adminRating"] = decimalRating(row["admin_rating"])
	}
	if row["player_score"] != nil {
		item["nintendoLifeRating"] = decimalRating(row["player_score"])
		if web {
			item["nintendoLifeVotes"] = num(row["votes"])
		}
	}
}

func decimalRating(v any) float64 {
	score, err := strconv.ParseFloat(str(v), 64)
	must(err)
	return score
}

func compareGBRatings(a, b M) int {
	score := func(game M) float64 {
		if v, ok := game["adminRating"].(float64); ok {
			return v
		}
		v, _ := game["nintendoLifeRating"].(float64)
		return v
	}
	return cmp.Compare(score(b), score(a))
}

// Seed only during explicit migrations. A later catalog revision always wins,
// and the separate administrator override is never touched by this upsert.
func (c *C) seedGBRatings() {
	data, err := os.ReadFile(filepath.Join(c.DatabaseDir, "gb-nintendo-life.json"))
	must(err)
	var catalog struct {
		Revision int
		Games    []struct {
			Path  string
			Score float64
			Votes int
			SHA   []string
		}
	}
	must(json.Unmarshal(data, &catalog))
	pathRE := regexp.MustCompile(`^(gameboy|gbc|nes)/[a-z0-9_-]+$`)
	seen := make(map[string]bool)
	for _, sha := range modifiedFC {
		seen[sha] = true
	}
	var args []any
	for _, game := range catalog.Games {
		if !pathRE.MatchString(game.Path) || !validRating(game.Score) || game.Votes < 1 {
			panic("invalid cartridge rating")
		}
		for _, sha := range game.SHA {
			if !tokenRE.MatchString(sha) || seen[sha] {
				panic("invalid or duplicate rating fingerprint")
			}
			seen[sha] = true
			args = append(args, sha, game.Path, game.Score, game.Votes, catalog.Revision)
		}
	}
	if len(args) == 0 || catalog.Revision < 1 {
		panic("invalid cartridge rating catalog")
	}
	values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", len(args)/5), ",")
	c.exec(`INSERT INTO gb_nintendo_life (sha,game_path,player_score,votes,revision) VALUES `+values+` AS incoming
        ON DUPLICATE KEY UPDATE
        game_path=IF(incoming.revision>gb_nintendo_life.revision,incoming.game_path,gb_nintendo_life.game_path),
        player_score=IF(incoming.revision>gb_nintendo_life.revision,incoming.player_score,gb_nintendo_life.player_score),
        votes=IF(incoming.revision>gb_nintendo_life.revision,incoming.votes,gb_nintendo_life.votes),
        revision=GREATEST(incoming.revision,gb_nintendo_life.revision)`, args...)
}
