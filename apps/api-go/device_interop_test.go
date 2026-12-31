package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Optional migration check. The Go server and the original Node app each
// listen on a random loopback port and share isolated test storage.
func TestNodeInterop(t *testing.T) {
	if os.Getenv("TEST_NODE_INTEROP") != "1" {
		t.Skip("set TEST_NODE_INTEROP=1 to compare with the Node 24 API")
	}
	if os.Getenv("TEST_MYSQL_PORT") == "" || os.Getenv("TEST_REDIS_URL") == "" {
		t.Fatal("TEST_MYSQL_PORT and TEST_REDIS_URL are required")
	}
	a := testApp(t)
	a.loadGallery()
	ts := httptest.NewServer(a.handler())
	defer ts.Close()
	payload, err := json.Marshal(M{"go": ts.URL, "appId": a.AppID, "appSecret": a.Secret, "publicOrigin": a.Origin})
	must(err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "interop.mjs")
	cmd.Stdin = bytes.NewReader(payload)
	// Only the script's summary goes into test output. Provider and database
	// exceptions can contain the request data and must stay out of CI logs.
	var summary bytes.Buffer
	cmd.Stdout = &summary
	err = cmd.Run()
	var routes []string
	for _, line := range strings.Split(summary.String(), "\n") {
		if raw, ok := strings.CutPrefix(line, "routes="); ok {
			must(json.Unmarshal([]byte(raw), &routes))
		} else if line != "" {
			t.Log(line)
		}
	}
	if len(routes) == 0 {
		t.Error("Node did not enumerate its routes")
	}
	checkExpressRoutes(t, a, routes)
	if err != nil {
		t.Fatalf("local API interoperability test failed (%v), requires Node 24 and installed apps/api dependencies", err)
	}
}

// Express route baseline including the controller catalog. No private source checkout
// or cross-repository credentials are needed for the public CI job.
func TestV1Routes(t *testing.T) {
	b, err := os.ReadFile("testdata/v1-routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	routes := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(routes) != 126 {
		t.Fatalf("incomplete baseline: %d routes", len(routes))
	}
	a := &App{}
	a.handler()
	checkExpressRoutes(t, a, routes)
}

func checkExpressRoutes(t *testing.T, a *App, routes []string) {
	t.Helper()
	param := regexp.MustCompile(`:[a-zA-Z0-9_]+`)
	for _, route := range routes {
		method, path, _ := strings.Cut(route, " ")
		r := httptest.NewRequest(method, param.ReplaceAllString(path, "sample"), nil)
		_, pattern := a.mux.Handler(r)
		expected := param.ReplaceAllStringFunc(route, func(s string) string { return "{" + s[1:] + "}" })
		if pattern != expected {
			t.Errorf("%s: got %s", expected, pattern)
		}
	}
	t.Logf("checked %d registered Express routes against Go ServeMux", len(routes))
}
