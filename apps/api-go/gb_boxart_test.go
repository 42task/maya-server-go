package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

// Synthetic containers only. Each placeholder contains a format marker and
// an identifying byte, with no encoded pictures or external dependencies.
func fakeBoxArt() []byte {
	keys := make(map[string]int)
	lengths := make([]int, 2209)
	for i := range lengths {
		lengths[i] = 12
	}
	for i := range 5203 {
		keys[fmt.Sprintf("%064x", i)] = i % len(lengths)
	}
	keys[strings.Repeat("f", 32)+":32768"] = 0
	header, err := json.Marshal(M{"version": 1, "lengths": lengths, "keys": keys})
	must(err)
	data := make([]byte, len(header)+1+len(lengths)*(12+4096)+sha256.Size)
	copy(data, header)
	data[len(header)] = '\n'
	for off := len(header) + 1; off < len(data)-sha256.Size; off += 12 + 4096 {
		copy(data[off+8:], "WEBP")
		data[off+12] = 2
	}
	sum := sha256.Sum256(data[:len(data)-sha256.Size])
	copy(data[len(data)-sha256.Size:], sum[:])
	return data
}

func fakeIllustrations() []byte {
	keys := make(map[string]int)
	images := make([]galleryPair, 100)
	mono := make([]byte, 4096)
	mono[0] = 1
	for i := range images {
		keys[fmt.Sprintf("%064x", i+10000)] = i
		images[i] = galleryPair{[]byte("........WEBP"), mono}
	}
	keys[strings.Repeat("0", 64)] = 0
	keys[strings.Repeat("f", 32)+":32768"] = 1
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	must(json.NewEncoder(z).Encode(M{"version": 2, "keys": keys, "images": images}))
	must(z.Close())
	return buf.Bytes()
}

func TestGBBoxArtPriority(t *testing.T) {
	app := &App{defaultArt: sticker{source: "default"}}
	files := fstest.MapFS{"gb-gallery.json.gz": {Data: fakeIllustrations()}, "gb-boxart.bin": {Data: fakeBoxArt()}}
	app.loadCoverIndexes(files)
	if app.gbCoverCount != 2309 {
		t.Fatalf("cover count %d", app.gbCoverCount)
	}
	md5 := strings.Repeat("f", 32)
	for _, tc := range []struct {
		sha    string
		marker byte
	}{
		{strings.Repeat("0", 64), 2},     // Box wins an exact SHA overlap.
		{fmt.Sprintf("%064x", 10000), 1}, // Illustration SHA wins over box MD5.
		{strings.Repeat("e", 64), 2},     // Box wins the secondary key overlap.
	} {
		r := app.automaticArt(tc.sha, md5, 32768)
		if r.source != "catalog" || r.mono[0] != tc.marker {
			t.Fatalf("wrong source for %s", tc.sha)
		}
	}
	if app.automaticArt(strings.Repeat("e", 64), md5, 65536).source != "default" {
		t.Fatal("secondary matched wrong size")
	}
	box := app.art[strings.Repeat("0", 64)]
	alias := app.art[md5+":32768"]
	if &box.webp[0] != &alias.webp[0] || cap(box.webp) != 12 || cap(box.mono) != 4096 {
		t.Fatal("unexpected packed slices")
	}
	files["gb-gallery.json.gz"].Data = []byte("not gzip")
	app.loadCoverIndexes(files)
	if app.gbCoverCount != 2209 {
		t.Fatal("invalid illustrations affected expansion")
	}
	delete(files, "gb-boxart.bin")
	app.loadCoverIndexes(files)
	if app.gbCoverCount != 0 || app.automaticArt("", md5, 32768).source != "default" {
		t.Fatal("missing fallback")
	}
}

func TestGBBoxArtIndependentFallback(t *testing.T) {
	app := &App{}
	box := fakeBoxArt()
	files := fstest.MapFS{"gb-gallery.json.gz": {Data: fakeIllustrations()}}
	verify := func(t *testing.T) {
		t.Helper()
		app.loadCoverIndexes(files)
		if app.gbCoverCount != 100 || app.automaticArt(strings.Repeat("0", 64), "", 0).mono[0] != 1 {
			t.Fatal("expansion altered original gallery")
		}
	}
	verify(t)
	files["gb-boxart.bin"] = &fstest.MapFile{Data: box}
	box[len(box)-1] ^= 1
	verify(t)
	// Keep a valid checksum when testing structural errors. Make changes
	// in place so no case needs another copy of the full binary container.
	for _, tc := range []struct{ name, from, to string }{
		{"version", `"version":1`, `"version":9`},
		{"key-count", strings.Repeat("0", 64), fmt.Sprintf("%064x", 1)},
		{"image-count", `"lengths":[12,12`, `"lengths":[12   `},
		{"length", `"lengths":[12`, `"lengths":[11`},
		{"truncated", `"lengths":[12`, `"lengths":[13`},
		{"key", strings.Repeat("0", 64), "z" + strings.Repeat("0", 63)},
		{"index", `":1000,`, `":9999,`},
		{"null", `":1000,`, `":null,`},
		{"webp", "WEBP", "XXXX"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pos := bytes.Index(box, []byte(tc.from))
			if pos < 0 || len(tc.from) != len(tc.to) {
				t.Fatal("bad test fixture")
			}
			copy(box[pos:], tc.to)
			defer copy(box[pos:], tc.from)
			sum := sha256.Sum256(box[:len(box)-sha256.Size])
			copy(box[len(box)-sha256.Size:], sum[:])
			verify(t)
		})
	}
}
