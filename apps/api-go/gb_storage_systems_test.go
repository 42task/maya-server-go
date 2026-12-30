package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Build only synthetic iNES data. No game content is needed to validate the
// trainer offset, bank counts, mapper or digest over a full readback.
func testINES(prg, chr, flags, high, ram byte) []byte {
	size := 16 + int(prg)*16384 + int(chr)*8192
	if flags&4 != 0 {
		size += 512
	}
	b := make([]byte, size)
	copy(b, []byte{'N', 'E', 'S', 0x1a, prg, chr, flags, high, ram})
	return b
}

func TestGBStorageFCHeader(t *testing.T) {
	for _, rom := range [][]byte{
		testINES(1, 0, 0, 0, 0), testINES(2, 1, 4, 0, 1), testINES(4, 2, 0x48, 0, 8),
		testINES(128, 128, 0x84, 0xe0, 4),
	} {
		size := gbBytes(M{"bytes": float64(len(rom))})
		if checkGbHeader(rom[:16], size, "", true) != "FC" {
			t.Fatal("system")
		}
		gameFails(t, "GB_INVALID_ROM", func() { checkGbHeader(rom[:16], size, "", false) })
	}
	for _, size := range []any{16 + 8192, 16399, 16401, 16 + 512 + 128*24576 + 8192, 32768.5} {
		gameFails(t, "GB_INVALID_SIZE", func() { gbBytes(M{"bytes": size}) })
	}
	for _, rom := range [][]byte{
		testINES(0, 2, 0, 0, 0), testINES(3, 1, 0x10, 0, 0), testINES(1, 3, 0x10, 0, 0),
		testINES(4, 0, 0, 0, 0), testINES(1, 2, 0, 0, 0), testINES(2, 1, 0, 0, 16),
	} {
		gameFails(t, "GB_INVALID_ROM", func() { checkGbHeader(rom[:16], int64(len(rom)), "", true) })
	}
	rom := testINES(1, 0, 4, 0, 0)
	for _, n := range []int{0, 15, 17, 80} {
		gameFails(t, "GB_INVALID_ROM", func() { checkGbHeader(rom[:n], int64(len(rom)), "", true) })
	}
}

func gbSyntheticStorage(t *testing.T, body []byte, status int, declared int64) *C {
	t.Helper()
	a := &App{Storage: true, HTTP: httpClient()}
	a.cos.expiry = time.Now().Add(time.Minute)
	a.cos.value = M{"TmpSecretId": "example", "TmpSecretKey": "test-only", "Token": "example", "ExpiredTime": time.Now().Unix() + 600}
	a.HTTP.Transport = deviceTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || req.URL.Host != gbHost || req.URL.Path != "/gb/example.bin" || !strings.Contains(req.URL.RawQuery, "q-signature=") {
			return nil, fmt.Errorf("unexpected COS request")
		}
		// Split both possible header locations across multiple chunks.
		var parts []io.Reader
		start := 0
		for _, end := range []int{3, 11, 259, 311, len(body)} {
			if end > start && end <= len(body) {
				parts = append(parts, bytes.NewReader(body[start:end]))
				start = end
			}
		}
		return &http.Response{StatusCode: status, ContentLength: declared, Body: io.NopCloser(io.MultiReader(parts...))}, nil
	})
	return testContext(a)
}

func TestGBStorageReadback(t *testing.T) {
	inspect := func(plain []byte, legacy bool) M {
		t.Helper()
		var seed string
		body := plain
		if legacy {
			key := bytes.Repeat([]byte{1}, 32)
			block, err := aes.NewCipher(key)
			must(err)
			body = make([]byte, len(plain))
			cipher.NewCTR(block, make([]byte, aes.BlockSize)).XORKeyStream(body, plain)
			seed = hex.EncodeToString(key)
		}
		n := int64(len(body))
		return gbSyntheticStorage(t, body, 200, n).inspectGbObject("example.bin", n, seed)
	}
	gb := gbTestBytes()
	compatible := bytes.Clone(gb)
	compatible[0x143] = 0x80
	compatible[0x14d] -= 0x80
	color := bytes.Clone(gb)
	color[0x143] = 0xc0
	color[0x14d] -= 0xc0
	fc := testINES(1, 0, 4, 0, 0)
	for _, tc := range []struct {
		rom    []byte
		legacy bool
		system string
	}{
		{gb, false, "GB"}, {gb, true, "GB"}, {compatible, false, "GB"}, {compatible, true, "GB"}, {color, false, "GBC"}, {fc, false, "FC"},
	} {
		r := inspect(tc.rom, tc.legacy)
		if r["system"] != tc.system || r["sha"] != hash(string(tc.rom)) || r["md5"] != fmt.Sprintf("%x", md5.Sum(tc.rom)) ||
			r["proofHash"] != hash(hash("\x01"+string(tc.rom))) {
			t.Fatalf("incorrect %s metadata, legacy=%t", tc.system, tc.legacy)
		}
	}
	gameFails(t, "GB_UNSUPPORTED_ROM", func() { inspect(color, true) })
	gameFails(t, "GB_INVALID_ROM", func() { inspect(fc, true) })
	for _, change := range [][2]int{{0, 0}, {7, 8}, {6, 0}, {6, 0xf4}, {6, 12}, {4, 2}, {8, 3}} {
		bad := bytes.Clone(fc)
		bad[change[0]] = byte(change[1])
		gameFails(t, "GB_INVALID_ROM", func() { inspect(bad, false) })
	}
	for _, offset := range []int{0x104, 0x148, 0x143, 0x149, 0x14d} {
		bad := bytes.Clone(gb)
		bad[offset] ^= 0xc0
		gameFails(t, "GB_INVALID_ROM", func() { inspect(bad, false) })
	}
	gb[0x147] = 0xff
	gameFails(t, "GB_UNSUPPORTED_ROM", func() { inspect(gb, false) })
}

func TestGBStoragePinnedRelease(t *testing.T) {
	header := gbTestBytes()[0x100:0x150]
	// A known Color release overrides the ordinary GB-compatible header.
	header[0x48] = 3
	header[0x4d] -= 3
	const release = "5d4a145d0a3fb6ae25d467006298069e2a17fbae3cad4f9ac33f4463901d4498"
	if checkGbHeader(header, 262144, release, true) != "GBC" || checkGbHeader(header, 262144, "", true) != "GB" {
		t.Fatal("incorrect pinned release system")
	}
}

func TestGBStorageResponseBounds(t *testing.T) {
	read := func(status int, declared int64, n int) M {
		return gbSyntheticStorage(t, make([]byte, n), status, declared).inspectGbObject("example.bin", 32768, "")
	}
	if read(404, 0, 0) != nil || read(200, 32767, 32767) != nil || read(200, 32768, 12) != nil ||
		read(200, 32768, 32767) != nil || read(200, 32768, 32769) != nil {
		t.Fatal("missing or inconsistent object accepted")
	}
	for _, status := range []int{302, 403, 500} {
		gameFails(t, "GB_CHECK_UNAVAILABLE", func() { read(status, 0, 0) })
	}
	c := gbSyntheticStorage(t, nil, 200, 0)
	u := text(c.gbUpload(16400, "")["url"])
	if !strings.HasPrefix(u, gbOrigin) || !strings.Contains(u, "q-header-list=content-length;content-type;host;x-cos-forbid-overwrite&") {
		t.Fatal("unexpected iNES upload signature")
	}
}
