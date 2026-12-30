package main

import (
	"reflect"
	"strings"
	"testing"
)

func wantCommunityError(t *testing.T, code string, fn func()) {
	t.Helper()
	defer func() {
		v := recover()
		if e, ok := v.(apiError); !ok || e.Code != code {
			t.Fatalf("wanted %s, got %v", code, v)
		}
	}()
	fn()
}

func TestCommunityInputs(t *testing.T) {
	key := "feedback-test-key-1"
	input := M{"title": "  练习模式 ", "content": "  想加教程🦆\r\n谢谢！ ", "submissionId": key}
	post := parseFeedback(input)
	if post != (feedbackInput{key: key, title: "练习模式", content: "想加教程🦆\n谢谢！", category: "discussion"}) {
		t.Fatal(post)
	}
	for _, category := range []string{"gameplay", "bug", "idea", "playtest", "help", "improvement", "discussion"} {
		input["category"] = category
		if parseFeedback(input).category != category {
			t.Fatal(category)
		}
	}
	for _, category := range []any{"other", "", nil, 1, []string{"bug"}} {
		input["category"] = category
		wantCommunityError(t, "INVALID_DESIGN_FEEDBACK_CATEGORY", func() { parseFeedback(input) })
	}
	input["parentId"] = strings.Repeat("a", 32)
	wantCommunityError(t, "INVALID_DESIGN_FEEDBACK_TITLE", func() { parseFeedback(input) })
	delete(input, "title")
	wantCommunityError(t, "INVALID_DESIGN_FEEDBACK_CATEGORY", func() { parseFeedback(input) })
	input["category"] = nil
	reply := parseFeedback(input)
	if reply.title != nil || reply.category != nil || reply.parent != input["parentId"] {
		t.Fatal(reply)
	}
	for _, v := range []any{"两个", "含\x00字符", strings.Repeat("🦆", 501), nil, true} {
		input["content"] = v
		wantCommunityError(t, "INVALID_DESIGN_FEEDBACK", func() { parseFeedback(input) })
	}
	input["content"] = strings.Repeat("🦆", 500)
	input["submissionId"] = "forged key !"
	wantCommunityError(t, "INVALID_SUBMISSION_ID", func() { parseFeedback(input) })
}

func TestCommunityNodeCursors(t *testing.T) {
	// Vectors from src/time-id-cursor.ts, including non-ASCII and HTML characters.
	c := &C{App: &App{AppID: "wx0000000000000000", Secret: "sample-secret"}}
	rows := []M{{"id": strings.Repeat("9", 32), "createdAt": "2026-05-01T15:00:00.123Z"}, {}}
	for _, tc := range []struct {
		cursor    communityCursor
		signature string
	}{
		{c.pageCursor("design-feedback", "search", "text", "字<&>☀", "category", "bug"), "RPUfEXA0ZAHwSmJnJYwnTp2U6eaHJmSD0LY0gRJHOZ8"},
		{c.pageCursor("design-feedback", "search", "text", "斜\\线\"\u2028文\u2029字"), "3RPL9R2rxeW3yYQzn1vTXoPXXb0zGgOjbMuz5FV5buk"},
		{c.pageCursor("announcement", "public"), "_XVsMBwUuYgOPDz9MVVeO51U0RQD7AAq79oDswsS8t0"},
	} {
		cursor := tc.cursor
		expected := "MjAyNi0wNS0wMVQxNTowMDowMC4xMjNafDk5OTk5OTk5OTk5OTk5OTk5OTk5OTk5OTk5OTk5OTk5." + tc.signature
		if got := cursor.page(rows, 1, "createdAt")["nextCursor"]; got != expected {
			t.Fatal(got)
		}
		sql, args := cursor.boundary(expected, "created_at", "id")
		stamp := "2026-05-01 15:00:00.123"
		if sql == "" || !reflect.DeepEqual(args, []any{stamp, stamp, rows[0]["id"]}) {
			t.Fatal(sql, args)
		}
		for _, invalid := range []any{expected[:119], "", "garbage", []string{expected}} {
			wantCommunityError(t, cursor.code, func() { cursor.boundary(invalid, "created_at", "id") })
		}
		cursor.scope = append(cursor.scope, "private")
		wantCommunityError(t, cursor.code, func() { cursor.boundary(expected, "created_at", "id") })
	}
}
