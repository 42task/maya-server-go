package main

import (
	"net/http/httptest"
	"testing"
)

func TestCallVocabulary(t *testing.T) {
	sample := "00:07｜茶楼附近｜端起茶杯小啜"
	batch := func(items ...any) M { return M{"messages": items} }
	first := M{"seq": 1.0, "text": sample}
	if got := parseTelegrams(batch(first, M{"seq": 2.0, "text": "121:59｜西街南段｜停步"})); len(got) != 2 || got[1].seconds != 7319 {
		t.Fatal("unexpected batch")
	}
	for _, body := range []M{
		{}, {"messages": nil}, {"messages": []any{}, "userID": "extra"}, batch(nil),
		batch(M{"seq": 1.0, "text": sample, "actor": 7}), batch(first, first),
		batch(M{"seq": 1.0, "text": "00:02｜茶楼附近｜间谍"}),
		batch(M{"seq": 1.0, "text": "00:60｜茶楼附近｜停步"}),
		batch(M{"seq": 1.0, "text": "01:02｜舞厅｜停步"}),
		batch(M{"seq": 1.5, "text": sample}), batch(M{"seq": 20001.0, "text": sample}),
		batch(M{"seq": "1", "text": sample}), batch(make([]any, 51)...),
	} {
		wantCommunityError(t, "INVALID_INPUT", func() { parseTelegrams(body) })
	}
}

func TestCallRelay(t *testing.T) {
	h, c := testCommunity(t)
	_, one := h.mini("")
	_, two := h.mini("")
	const calls = "/diezhan/calls"
	h.do(422, "POST", calls, "", M{"number": "12345678"})
	opened := h.do(201, "POST", calls, "", nil)
	other := h.do(201, "POST", calls, "", nil)
	writer, id := text(opened["writerToken"]), text(opened["callId"])
	if !tokenRE.MatchString(writer) || !idRE.MatchString(id) || !dialNumberRE.MatchString(text(opened["number"])) {
		t.Fatal("unexpected call credentials")
	}
	path := calls + "/" + id
	dial := M{"number": opened["number"]}
	h.do(401, "POST", "/diezhan/dial", writer, dial)
	h.do(404, "GET", path+"/messages", one, nil)
	heartbeat := M{"messages": []any{}}
	h.do(404, "POST", path+"/sync", text(other["writerToken"]), heartbeat)
	if h.do(200, "POST", path+"/sync", writer, heartbeat)["connected"] != false {
		t.Fatal("connected before dial")
	}
	line := func(i int) M { return M{"seq": i, "text": "00:07｜茶楼附近｜端起茶杯小啜"} }
	h.do(409, "POST", path+"/sync", writer, M{"messages": []M{line(2)}})
	batch := make([]M, 50)
	for i := range batch {
		batch[i] = line(i + 1)
	}
	syncs := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { syncs <- h.request("POST", path+"/sync", writer, M{"messages": batch}) }()
	}
	for range 2 {
		if h.read(200, <-syncs)["ack"] != float64(50) {
			t.Fatal("invalid concurrent ack")
		}
	}
	h.migrate(c.Ctx)
	replies := make([]chan *httptest.ResponseRecorder, 2)
	for i, token := range []string{one, two} {
		replies[i] = make(chan *httptest.ResponseRecorder, 1)
		go func() { replies[i] <- h.request("POST", "/diezhan/dial", token, dial) }()
	}
	first, second := <-replies[0], <-replies[1]
	if first.Code != 200 {
		one, two = two, one
		first, second = second, first
	}
	if res := h.read(200, first); res["callId"] != id || len(res) != 3 {
		t.Fatal("dial")
	}
	if h.read(409, second)["error"].(M)["code"] != "LINE_BUSY" {
		t.Fatal("dial collision")
	}
	h.do(200, "POST", "/diezhan/dial", one, dial)
	h.do(404, "GET", path+"/messages", two, nil)
	h.do(200, "DELETE", path+"/listener", two, nil)
	if h.do(200, "POST", path+"/sync", writer, M{"messages": []M{line(50), line(51)}})["connected"] != true {
		t.Fatal("not connected")
	}
	h.do(409, "POST", path+"/sync", writer, M{"messages": []M{{"seq": 51, "text": "00:08｜舞厅附近｜停步"}}})
	h.do(409, "POST", path+"/sync", writer, M{"messages": []M{line(52), {"seq": 53, "text": "00:02｜舞厅附近｜停步"}}})
	page := h.do(200, "GET", path+"/messages", one, nil)
	if len(page["messages"].([]any)) != 50 || page["hasMore"] != true {
		t.Fatal("first page")
	}
	next := h.do(200, "GET", path+"/messages?after=50", one, nil)
	if len(next["messages"].([]any)) != 1 || next["hasMore"] != false || next["messages"].([]any)[0].(M)["seq"] != float64(51) {
		t.Fatal("pagination or rollback")
	}
	h.do(422, "GET", path+"/messages?after=0&after=1", one, nil)
	c.exec("UPDATE game_diezhan_call SET listener_seen_at=UTC_TIMESTAMP(3)-INTERVAL 31 SECOND WHERE id=?", id)
	if h.do(200, "POST", path+"/sync", writer, heartbeat)["connected"] != false {
		t.Fatal("stale connection")
	}
	h.do(409, "POST", "/diezhan/dial", two, dial)
	h.do(200, "DELETE", path+"/listener", one, nil)
	h.do(200, "POST", "/diezhan/dial", two, dial)
	h.do(200, "DELETE", path, text(other["writerToken"]), nil)
	h.do(200, "GET", path+"/messages", two, nil)
	h.do(200, "DELETE", path, writer, nil)
	h.do(404, "GET", path+"/messages", two, nil)
	if c.one("SELECT seq FROM game_diezhan_message WHERE call_id=?", id) != nil {
		t.Fatal("orphan messages")
	}
	c.exec("UPDATE game_diezhan_call SET expires_at=UTC_TIMESTAMP(3)-INTERVAL 1 SECOND WHERE id=?", other["callId"])
	h.do(410, "POST", "/diezhan/dial", two, M{"number": other["number"]})
	h.do(410, "POST", calls+"/"+text(other["callId"])+"/sync", text(other["writerToken"]), heartbeat)
	h.cleanup(c.Ctx, false)
	if c.one("SELECT id FROM game_diezhan_call WHERE id=?", other["callId"]) != nil {
		t.Fatal("expired call retained")
	}
}
