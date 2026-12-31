package main

import (
	"encoding/base64"
	"regexp"
	"slices"
	"strings"
)

const (
	gbPageSize    = 128
	gbSharedPages = 32
)

func (g gbLibrary) capacity() int {
	if g.personal {
		return gbPageSize
	}
	return gbSharedPages * gbPageSize
}

var gbRawObject = regexp.MustCompile(`^r1_[a-f0-9]{24}_[a-f0-9]{40}\.bin$`)

// Color releases are gated by the same capability on list and download.
var gbReleases = []struct {
	sha  string
	size int64
}{
	{"5d4a145d0a3fb6ae25d467006298069e2a17fbae3cad4f9ac33f4463901d4498", 262144},
	{"6c0d023d23ec31b131861b41837969773a7e759713fc22aebc8fd551fadb4472", 1048576},
	{"962c5da34ac71c884e86809da3874a6168e204342df0725e6dcdff4ae8d6e891", 524288},
	{"32bcab4c33cab02afdcf682c10f95cb669e4aeb790121e34aa75a6c14b32ddff", 4194304},
}

func refluxRelease(sha string) int64 {
	for _, r := range gbReleases {
		if r.sha == sha {
			return r.size
		}
	}
	return 0
}

func supportedReflux(flags []string) int {
	if len(flags) == 1 {
		switch flags[0] {
		case "reflux-v1":
			return 3
		case "reflux-v2":
			return len(gbReleases)
		}
	}
	return 0
}

func (g gbLibrary) checkRelease(sha string, size int64, raw bool) {
	if expected := refluxRelease(sha); expected != 0 && (g.personal || !raw || expected != size) {
		fail(422, "GB_UNSUPPORTED_ROM", "这款彩色游戏仅支持共享库原版卡带")
	}
}

func gbMissing() { fail(404, "GB_GAME_MISSING", "卡带已下架，请刷新游戏库") }

func gbInvalid() { fail(422, "GB_INVALID_GAME", "请核对游戏名称、卡带和 COS 对象") }

func (g gbLibrary) withArtwork() string {
	return g.table() + " c LEFT JOIN gb_rom r ON r.appid=c.appid AND r.sha=c.sha AND r.byte_size=c.byte_size"
}

// Pinned releases have their own capability check. Unindexed legacy entries
// remain playable as GB games even when the device predates systems support.
func gbVisibleSystem(row M, release int64, multiSystem bool) string {
	if release != 0 {
		return "GBC"
	}
	system := str(row["console_type"])
	if system == "" || system == "GB" {
		return "GB"
	}
	if !multiSystem {
		return ""
	}
	return system
}

type gbListOptions struct {
	web, mono, multiSystem, ranked bool
	releases, page                 int
}

func (g gbLibrary) deviceRows(opts gbListOptions) []M {
	art := ""
	if opts.mono {
		art = ",r.md5,c.cover_mono AS sticker"
	}
	var allowed, excluded []any
	for i, release := range gbReleases {
		if i < opts.releases {
			allowed = append(allowed, release.sha)
		} else {
			excluded = append(excluded, release.sha)
		}
	}
	placeholders := func(items []any) string {
		return "(?" + strings.Repeat(",?", len(items)-1) + ")"
	}
	pinned := "0"
	if len(allowed) > 0 {
		pinned = "c.sha IN " + placeholders(allowed)
	}
	args := append(allowed, g.AppID, g.owner)
	filter := ""
	if len(excluded) > 0 {
		filter += " AND c.sha NOT IN " + placeholders(excluded)
		args = append(args, excluded...)
	}
	if !opts.multiSystem {
		filter += " AND (r.console_type IS NULL OR r.console_type='GB' OR " + pinned + ")"
		args = append(args, allowed...)
	}
	// Legacy clients select the oldest batch first and display it newest first.
	from, order := g.withArtwork(), "pinned DESC,c.updated_at ASC,c.sha DESC"
	if opts.ranked {
		cols, rank := g.ratingSQL()
		art += "," + cols
		from = g.withRatings()
		order = rank + ",pinned DESC,c.updated_at DESC,c.sha"
	}
	rows := g.query("SELECT c.name,c.sha,c.byte_size,r.console_type,"+pinned+" AS pinned"+art+
		" FROM "+from+" WHERE c.appid=? AND c.owner_id=?"+filter+
		" ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, gbPageSize, opts.page*gbPageSize)...)
	if !opts.ranked {
		slices.Reverse(rows)
	}
	return rows
}

func (g gbLibrary) list(opts gbListOptions) []M {
	if g.personal {
		opts.releases = 0
	}
	var rows []M
	if opts.web {
		columns, order := g.ratingSQL()
		rows = g.query(`SELECT c.name,c.sha,c.byte_size,r.console_type,r.md5,c.object_name,
            c.cover_webp IS NOT NULL AS custom,`+columns+" FROM "+g.withRatings()+
			" WHERE c.appid=? AND c.owner_id=? ORDER BY "+order+",c.updated_at DESC,c.sha LIMIT ?", g.AppID, g.owner, g.capacity())
	} else {
		rows = g.deviceRows(opts)
	}
	ordinary := make([]M, 0, len(rows))
	color := map[string]M{}
	for _, r := range rows {
		sha, size := str(r["sha"]), num(r["byte_size"])
		expected := refluxRelease(sha)
		system := gbVisibleSystem(r, expected, opts.web || opts.multiSystem)
		if system == "" {
			continue
		}
		item := M{"name": str(r["name"]), "sha": sha, "bytes": size}
		if opts.web || opts.ranked {
			addGBRating(item, r, opts.web)
		}
		if opts.web || opts.multiSystem {
			item["system"] = system
		}
		if opts.web {
			item["url"] = nil
			if file := str(r["object_name"]); file != "" {
				item["url"] = gbOrigin + file
			}
			item["hasCover"] = true
			item["coverSource"] = "custom"
			if num(r["custom"]) == 0 {
				item["coverSource"] = g.automaticArt(sha, str(r["md5"]), size).source
			}
		} else if opts.mono {
			bytes, _ := r["sticker"].([]byte)
			if bytes == nil {
				bytes = g.automaticArt(sha, str(r["md5"]), size).mono
			}
			item["mono"] = base64.StdEncoding.EncodeToString(bytes)
		}
		if expected != 0 {
			if expected == size {
				color[sha] = item
			}
			continue
		}
		ordinary = append(ordinary, item)
	}
	items := make([]M, 0, len(rows))
	for _, release := range gbReleases[:opts.releases] {
		if item := color[release.sha]; item != nil {
			item["gbc"], item["author"] = true, "reflux"
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		return ordinary
	}
	items = append(items, ordinary...)
	// Feature supported Reflux releases only within a score tie.
	if opts.web || opts.ranked {
		slices.SortStableFunc(items, compareGBRatings)
	}
	return items
}

func (g gbLibrary) verifyFile() string {
	if len(g.Body) != 1 {
		gbInvalid()
	}
	file := gbObject(g.Body["url"])
	if (g.personal || strings.HasPrefix(file, "r1_")) && !strings.HasPrefix(file, g.rawPrefix()) {
		gbMissing()
	}
	row := g.one("SELECT owner_id FROM "+g.table()+" WHERE appid=? AND object_name=?", g.AppID, file)
	if row != nil && str(row["owner_id"]) != g.owner {
		gbMissing()
	}
	return file
}

func (g gbLibrary) cover(sha string) []byte {
	if !tokenRE.MatchString(sha) {
		gbMissing()
	}
	row := g.one("SELECT c.byte_size,r.md5,c.cover_webp AS sticker FROM "+g.withArtwork()+
		" WHERE c.appid=? AND c.owner_id=? AND c.sha=?", g.AppID, g.owner, sha)
	if row == nil {
		gbMissing()
	}
	if img, ok := row["sticker"].([]byte); ok {
		return img
	}
	return g.automaticArt(sha, str(row["md5"]), num(row["byte_size"])).webp
}

func (g gbLibrary) setCover() M {
	sha := text(g.Body["sha"])
	if len(g.Body) != 2 || !tokenRE.MatchString(sha) {
		gbInvalid()
	}
	cover := normalizeCover(g.Body["image"])
	mono := packMono(cover)
	n, err := g.exec("UPDATE "+g.table()+" SET cover_webp=?,cover_mono=? WHERE appid=? AND owner_id=? AND sha=?",
		cover, mono, g.AppID, g.owner, sha).RowsAffected()
	must(err)
	// MySQL may return zero for an exact retry.
	if n == 0 && g.one("SELECT 1 FROM "+g.table()+" WHERE appid=? AND owner_id=? AND sha=?", g.AppID, g.owner, sha) == nil {
		gbMissing()
	}
	return M{"ok": true}
}

func (g gbLibrary) download(sha string, releases int, multiSystem bool) M {
	if !tokenRE.MatchString(sha) {
		gbMissing()
	}
	expected := refluxRelease(sha)
	if expected != 0 {
		enabled := false
		for _, release := range gbReleases[:releases] {
			if release.sha == sha {
				enabled = true
			}
		}
		if g.personal || !enabled {
			gbMissing()
		}
	}
	row := g.one("SELECT c.object_name,c.byte_size,c.sealed_key,r.console_type FROM "+g.withArtwork()+
		" WHERE c.appid=? AND c.owner_id=? AND c.sha=?", g.AppID, g.owner, sha)
	if row == nil || gbVisibleSystem(row, expected, multiSystem) == "" ||
		(expected != 0 && (num(row["byte_size"]) != expected || row["sealed_key"] != nil)) {
		gbMissing()
	}
	size := gbBytes(M{"bytes": float64(num(row["byte_size"]))})
	file := str(row["object_name"])
	var seed any
	switch {
	case row["sealed_key"] != nil:
		seed = g.unseal(sha, file, size, row["sealed_key"].([]byte))
	case row["object_name"] == nil:
		// Linked entries have no direct web URL. Resolve a shared object only
		// after verifying the owner's entry and exact content metadata.
		rom := g.one("SELECT object_name FROM gb_rom WHERE appid=? AND sha=? AND byte_size=?", g.AppID, sha, size)
		file = str(rom["object_name"])
		if !gbRawObject.MatchString(file) {
			gbMissing()
		}
	case !strings.HasPrefix(file, g.rawPrefix()):
		gbMissing()
	}
	ticket := g.gbRead(file)
	ticket["sha"], ticket["bytes"], ticket["seed"] = sha, size, seed
	return ticket
}
