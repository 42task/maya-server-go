package main

import (
	"context"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Reuse the release SQL, including its restart markers. MySQL DDL commits
// implicitly. Inspect each column/index before replaying its atomic ALTER.
var addition = regexp.MustCompile(`(?i)^ALTER TABLE (\w+)\s+ADD (COLUMN|KEY|INDEX) (\w+)`)

func (c *C) ddl(q string) {
	if m := addition.FindStringSubmatch(q); m != nil {
		check := "SELECT 1 FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=? AND index_name=? LIMIT 1"
		if strings.EqualFold(m[2], "COLUMN") {
			check = "SELECT 1 FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name=?"
		}
		if c.one(check, m[1], m[3]) != nil {
			return
		}
	} else if !strings.HasPrefix(q, "CREATE TABLE IF NOT EXISTS") {
		panic("unrecognized schema change")
	}
	c.exec(q)
}

func (c *C) statements(name string) []string {
	b, err := os.ReadFile(filepath.Join(c.DatabaseDir, name+".sql"))
	must(err)
	var out []string
	for _, s := range strings.Split(string(b), ";") {
		if q := strings.TrimSpace(s); q != "" {
			out = append(out, q)
		}
	}
	return out
}

func (c *C) schema(files ...string) {
	for _, f := range files {
		for _, q := range c.statements(f) {
			c.ddl(q)
		}
	}
}

func (a *App) migrate(ctx context.Context) {
	conn, err := a.DB.Conn(ctx)
	must(err)
	defer conn.Close()
	c := &C{App: a, Ctx: ctx, runner: conn}
	db := str(c.one("SELECT DATABASE() AS db")["db"])
	if db == "" {
		panic("database name required")
	}
	name := "maya:migrate:" + hash(db)[:48]
	if num(c.one("SELECT GET_LOCK(?,30) AS acquired", name)["acquired"]) != 1 {
		panic("schema lock unavailable")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var released int
		if conn.QueryRowContext(cleanup, "SELECT RELEASE_LOCK(?)", name).Scan(&released) != nil || released != 1 {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			panic("schema lock release failed")
		}
	}()
	c.schema("001-init", "002-week-index", "003-referrals", "004-rokid-binding")
	addBinding := func(kind string) {
		c.ddl("ALTER TABLE game_session ADD COLUMN " + kind + "_binding_id char(32) CHARACTER SET ascii COLLATE ascii_bin NULL, ADD KEY ix_session_" + kind + "_binding (" + kind + "_binding_id), ADD CONSTRAINT fk_session_" + kind + "_binding FOREIGN KEY (" + kind + "_binding_id) REFERENCES game_" + kind + "_binding(id) ON DELETE SET NULL")
	}
	addBinding("rokid")
	c.schema("006-admin-login", "007-social-sharing")
	if c.one(`SELECT 1 FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='game_run'
  AND column_name IN ('attempted','cleared','max_combo','perfects') AND (data_type<>'bigint' OR column_type NOT LIKE '%unsigned%') LIMIT 1`) != nil {
		c.exec(c.statements("008-endless-score-counters")[0])
	}
	score := c.statements("009-simple-scoring")
	for _, q := range score[:4] {
		c.ddl(q)
	}
	if c.one("SELECT 1 FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='game_run' AND column_name='scoring_version' AND column_default='2'") == nil {
		c.exec(score[4])
	}
	if c.one("SELECT 1 FROM game_schema_migration WHERE name='009-simple-scoring'") == nil {
		c.tx(func(t *C) {
			for _, q := range score[5:] {
				t.exec(q)
			}
		})
	}
	c.schema("010-user-avatar", "011-device-binding")
	addBinding("device")
	c.schema("012-design-feedback", "013-design-feedback-discussion", "014-workshop")
	c.ddl("ALTER TABLE game_workshop ADD COLUMN title_id varchar(24) CHARACTER SET ascii COLLATE ascii_bin NULL")
	c.schema("015-achievements", "016-weekly-challenge", "017-workshop-room", "018-growth-index", "019-play-events")
	c.schema("014-design-feedback-title", "015-design-feedback-pagination", "016-announcements",
		"018-design-feedback-deletion", "020-design-feedback-category", "021-minigame-records", "022-campaign-records")
	if c.one("SELECT 1 FROM information_schema.table_constraints WHERE constraint_schema=DATABASE() AND table_name='game_campaign_record' AND constraint_name='ck_campaign_record_forty' AND constraint_type='CHECK'") == nil {
		c.exec(c.statements("023-campaign-forty")[0])
	}
	c.schema("024-game-telemetry", "021-forum-achievements", "017-campaign-progress", "025-gb-library")
	required := func(table, col string) bool {
		return c.one("SELECT 1 FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name=? AND is_nullable='NO'", table, col) != nil
	}
	if required("gb_cartridge", "sealed_key") {
		c.exec("ALTER TABLE gb_cartridge MODIFY COLUMN sealed_key binary(60) NULL")
	}
	c.ddl("ALTER TABLE gb_cartridge ADD COLUMN cover_webp BLOB NULL")
	c.ddl("ALTER TABLE gb_cartridge ADD COLUMN cover_mono BLOB NULL")
	c.schema("019-device-security", "026-aiui-binding", "027-gb-personal", "028-rokid-identity", "029-gb-rom", "030-player-web", "031-diezhan-calls", "037-gb-play-sessions", "038-gb-systems", "039-gb-nintendo-life")
	c.seedGBRatings()
	c.schema("040-gb-admin-rating")
	for _, table := range []string{"gb_cartridge", "gb_personal_cartridge"} {
		if required(table, "object_name") {
			c.exec("ALTER TABLE " + table + " MODIFY COLUMN object_name varchar(128) CHARACTER SET ascii COLLATE ascii_bin NULL, ADD INDEX ix_gb_sha (appid,sha,byte_size)")
		}
	}
	c.exec(c.statements("005-invite-binding-qualification")[0])
	c.retireMistbell()
}

// Scope to the configured app. Never cascade a retired game's cleanup into
// another owner/game. Defer optional DDL until the cleanup transaction commits.
func (c *C) retireMistbell() {
	marker := "036-retire-mistbell-" + c.AppID
	if c.one("SELECT 1 FROM game_schema_migration WHERE name=?", marker) != nil {
		return
	}
	legacy := c.query(`SELECT table_name AS name FROM information_schema.tables WHERE table_schema=DATABASE() AND table_type='BASE TABLE' AND table_name IN ('game_mistbell_settings','game_mistbell_frameworks')`)
	c.tx(func(t *C) {
		t.query(`SELECT u.id FROM game_user u JOIN game_device_binding b ON b.user_id=u.id WHERE u.appid=? AND b.aiui_app_id='mistbell' FOR UPDATE`, t.AppID)
		if t.one(`SELECT 1 FROM game_device_binding b JOIN game_user u ON u.id=b.user_id
      WHERE u.appid=? AND b.aiui_app_id='mistbell' AND (
        EXISTS (SELECT 1 FROM game_rokid_device d LEFT JOIN game_rokid_identity i ON i.account_hash=d.account_hash
          WHERE d.binding_id=b.id AND (d.aiui_app_id<>b.aiui_app_id OR i.user_id<>b.user_id))
        OR EXISTS (SELECT 1 FROM game_session s WHERE s.device_binding_id=b.id
          AND (s.aiui_app_id<>b.aiui_app_id OR s.kind<>'device' OR NOT (s.user_id <=> b.user_id)))
        OR EXISTS (SELECT 1 FROM gb_browser_session g WHERE g.binding_id=b.id)
        OR EXISTS (SELECT 1 FROM game_admin_login_challenge c WHERE c.gb_binding_id=b.id)
      ) LIMIT 1`, t.AppID) != nil {
			panic("cross-game reference to retired binding")
		}
		identities := t.query(`SELECT DISTINCT d.account_hash,b.user_id FROM game_rokid_device d JOIN game_device_binding b ON b.id=d.binding_id JOIN game_user u ON u.id=b.user_id
  WHERE u.appid=? AND b.aiui_app_id='mistbell' AND d.account_hash IS NOT NULL`, t.AppID)
		for _, r := range legacy {
			table := str(r["name"])
			if table == "game_mistbell_settings" || table == "game_mistbell_frameworks" {
				t.exec("DELETE FROM "+table+" WHERE appid=?", t.AppID)
			}
		}
		for _, table := range []string{"game_secure_device_request", "game_secure_device_ticket", "game_session", "game_device_binding"} {
			q := "DELETE t FROM " + table + " t JOIN game_user u ON u.id=t.user_id WHERE u.appid=? AND t.aiui_app_id='mistbell'"
			if table == "game_session" {
				q += " AND t.kind='device'"
			}
			t.exec(q, t.AppID)
		}
		for _, r := range identities {
			h := r["account_hash"]
			t.exec(`DELETE FROM game_rokid_identity WHERE account_hash=? AND user_id=?
       AND NOT EXISTS (SELECT 1 FROM game_rokid_device WHERE account_hash=?)
       AND NOT EXISTS (SELECT 1 FROM game_rokid_binding WHERE account_hash=?)`, h, r["user_id"], h, h)
		}
	})
	if len(legacy) > 0 && c.one("SELECT 1 FROM game_user WHERE appid<>? LIMIT 1", c.AppID) == nil {
		for _, r := range legacy {
			table := str(r["name"])
			if table != "game_mistbell_settings" && table != "game_mistbell_frameworks" {
				continue
			}
			if c.one("SELECT 1 FROM "+table+" LIMIT 1") != nil {
				continue
			}
			// As in migration 036, managed MySQL may reserve DROP for a DBA.
			_, err := c.sql().ExecContext(c.Ctx, "DROP TABLE "+table)
			var denied *mysql.MySQLError
			if !errors.As(err, &denied) || denied.Number != 1142 {
				must(err)
			}
		}
	}
	c.exec("INSERT INTO game_schema_migration(name) VALUES (?)", marker)
}
