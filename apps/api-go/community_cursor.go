package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// The wire format is shared by the Node and Go processes during migration.
// Only the public position is encoded; filters and search terms are signed.
type communityCursor struct {
	key     []byte
	scope   []string
	code    string
	message string
}

func (c *C) timeIDCursor(domain, code, message string, filters ...string) communityCursor {
	mac := hmac.New(sha256.New, []byte(c.Secret))
	mac.Write([]byte(domain))
	return communityCursor{mac.Sum(nil), append([]string{c.AppID}, filters...), code, message}
}

func (c *C) pageCursor(kind string, filters ...string) communityCursor {
	code := "INVALID_DESIGN_FEEDBACK_CURSOR"
	if kind == "announcement" {
		code = "INVALID_ANNOUNCEMENT_CURSOR"
	}
	return c.timeIDCursor("maya/"+kind+"/cursor/v1", code, "分页位置已失效，请刷新后重试", filters...)
}

// JSON.stringify leaves Unicode line separators literal. Preserve a doubled
// backslash before decoding these two escapes so a literal escape stays literal.
var cursorSeparators = strings.NewReplacer(`\\`, `\\`, `\u2028`, "\u2028", `\u2029`, "\u2029")

func (p communityCursor) sign(encoded string) string {
	var payload bytes.Buffer
	enc := json.NewEncoder(&payload)
	enc.SetEscapeHTML(false)
	must(enc.Encode([]any{p.scope, encoded}))
	mac := hmac.New(sha256.New, p.key)
	mac.Write([]byte(cursorSeparators.Replace(strings.TrimSuffix(payload.String(), "\n"))))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

var cursorForm = regexp.MustCompile(`^[A-Za-z0-9_-]{76}\.[A-Za-z0-9_-]{43}$`)

func (p communityCursor) invalid() { fail(422, p.code, p.message) }

// All column names come from the calling query, never from the cursor.
func (p communityCursor) boundary(v any, timeCol, idCol string) (string, []any) {
	if v == nil {
		return "", nil
	}
	token := text(v)
	if !cursorForm.MatchString(token) {
		p.invalid()
	}
	encoded, signature, _ := strings.Cut(token, ".")
	if !hmac.Equal([]byte(signature), []byte(p.sign(encoded))) {
		p.invalid()
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	stamp, id, ok := strings.Cut(string(raw), "|")
	instant, timeErr := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || !ok || timeErr != nil || iso(instant) != stamp || !idRE.MatchString(id) {
		p.invalid()
	}
	value := sqlDate(instant)
	return " AND (" + timeCol + "<? OR (" + timeCol + "=? AND " + idCol + "<?))", []any{value, value, id}
}

func (p communityCursor) position(stamp, id string) string {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(stamp + "|" + id))
	return encoded + "." + p.sign(encoded)
}

func (p communityCursor) page(rows []M, limit int, timeField string) M {
	if rows == nil {
		rows = []M{}
	}
	page := M{"items": rows, "nextCursor": nil}
	if len(rows) > limit {
		last := rows[limit-1]
		page["items"] = rows[:limit]
		page["nextCursor"] = p.position(text(last[timeField]), text(last["id"]))
	}
	return page
}

// Distinguish omitted options from invalid repeated query parameters.
func (c *C) communityParam(name string) any {
	values, exists := c.R.URL.Query()[name]
	if !exists {
		return nil
	}
	if len(values) != 1 {
		return values
	}
	return values[0]
}
