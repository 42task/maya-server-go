package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/disintegration/imaging"
	"github.com/gen2brain/webp"
)

const maxAvatarBytes = 2 << 20

func invalidAvatar() {
	fail(422, "INVALID_AVATAR", "头像无效，请选择单帧 JPEG、PNG 或 WebP 图片")
}

func unsupportedAvatar() {
	fail(415, "UNSUPPORTED_AVATAR_TYPE", "头像仅支持 JPEG、PNG 或 WebP 图片")
}

func largeAvatar() { fail(413, "AVATAR_TOO_LARGE", "头像文件不得超过 2 MiB") }

func webpHeader(b []byte) bool {
	return len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP"
}

func validWebp(b []byte) bool { return len(b) <= 256<<10 && webpHeader(b) }

// Inspect actual container chunks rather than matching arbitrary compressed
// bytes. A still-image decoder alone may silently return an animation's frame 1.
func checkStill(b []byte) {
	switch {
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		for off := 8; off+12 <= len(b); {
			n := int(binary.BigEndian.Uint32(b[off:]))
			if n > len(b)-off-12 {
				invalidAvatar()
			}
			switch string(b[off+4 : off+8]) {
			case "acTL":
				invalidAvatar()
			case "IEND":
				return
			}
			off += 12 + n
		}
		invalidAvatar()
	case webpHeader(b):
		for off := 12; off+8 <= len(b); {
			n := int(binary.LittleEndian.Uint32(b[off+4:]))
			if n > len(b)-off-8 {
				invalidAvatar()
			}
			switch string(b[off : off+4]) {
			case "ANIM", "ANMF":
				invalidAvatar()
			case "VP8X":
				if n > 0 && b[off+8]&2 != 0 {
					invalidAvatar()
				}
			}
			off += 8 + n + n%2
		}
	default:
		prefix := strings.TrimSpace(string(b[:min(len(b), 256)]))
		for _, s := range []string{"<", "GIF87a", "GIF89a", "%PDF", "BM", "II*\x00", "MM\x00*"} {
			if strings.HasPrefix(prefix, s) {
				unsupportedAvatar()
			}
		}
		if len(b) >= 8 && string(b[4:8]) == "ftyp" {
			unsupportedAvatar()
		}
		invalidAvatar()
	}
}

func decodeStill(b []byte, cover bool) image.Image {
	checkStill(b)
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > 4194304 ||
		(cover && (cfg.Width != 128 || cfg.Height != 128)) {
		invalidAvatar()
	}
	var im image.Image
	if kind == "webp" {
		im, err = webp.Decode(bytes.NewReader(b), webp.Options{AutoRotate: !cover})
	} else {
		im, err = imaging.Decode(bytes.NewReader(b), imaging.AutoOrientation(!cover))
	}
	if err != nil || im == nil {
		invalidAvatar()
	}
	return im
}

func normalizeAvatar(data []byte) []byte {
	if len(data) > maxAvatarBytes {
		largeAvatar()
	}
	im := imaging.Fill(decodeStill(data, false), 256, 256, imaging.Center, imaging.Lanczos)
	var out bytes.Buffer
	if webp.Encode(&out, im, webp.Options{Quality: 82}) != nil || !validWebp(out.Bytes()) {
		invalidAvatar()
	}
	return out.Bytes()
}

func normalizeCover(value any) []byte {
	bad := func() { fail(422, "GB_INVALID_COVER", "请选择有效的卡带封面") }
	defer func() {
		if recover() != nil {
			bad()
		}
	}()
	s := text(value)
	if len(s) == 0 || len(s) > 10924 {
		bad()
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) > 8192 || base64.StdEncoding.EncodeToString(b) != s {
		bad()
	}
	im := imaging.Clone(decodeStill(b, true))
	for i := 3; i < len(im.Pix); i += 4 {
		im.Pix[i] = 255
	}
	var out bytes.Buffer
	if webp.Encode(&out, im, webp.Options{Lossless: true}) != nil || out.Len() > 65535 {
		bad()
	}
	return out.Bytes()
}

func packMono(cover []byte) []byte {
	im, err := webp.Decode(bytes.NewReader(cover))
	must(err)
	packed := make([]byte, 4096)
	for p := range 128 * 128 {
		px := color.NRGBAModel.Convert(im.At(p%128, p/128)).(color.NRGBA)
		y := (77*int(px.R) + 150*int(px.G) + 29*int(px.B)) >> 8
		var shade byte
		switch {
		case y >= 204:
			shade = 3
		case y >= 128:
			shade = 2
		case y >= 52:
			shade = 1
		}
		packed[p>>2] |= shade << (6 - (p&3)*2)
	}
	return packed
}

type sticker struct {
	source     string
	webp, mono []byte
}

var galleryKey = regexp.MustCompile(`^(?:[a-f0-9]{64}|[a-f0-9]{32}:\d{5,7})$`)

func (a *App) loadGallery() {
	fallback, err := os.ReadFile(filepath.Join(a.DatabaseDir, "gb-default.webp"))
	must(err)
	a.defaultArt = sticker{"default", fallback, packMono(fallback)}
	f, err := os.Open(filepath.Join(a.DatabaseDir, "gb-gallery.json.gz"))
	if os.IsNotExist(err) {
		return
	}
	defer func() {
		if recover() != nil {
			log.Print("GB cover index unreadable, using built-in art")
		}
	}()
	must(err)
	defer f.Close()
	z, err := gzip.NewReader(f)
	must(err)
	defer z.Close()
	var pack struct {
		Version int
		Keys    map[string]int
		Images  [][2][]byte
	}
	data, err := io.ReadAll(io.LimitReader(z, (64<<20)+1))
	must(err)
	if len(data) > 64<<20 || json.Unmarshal(data, &pack) != nil || pack.Version != 2 || len(pack.Images) != 100 {
		panic("invalid catalog")
	}
	index := map[string]sticker{}
	seen := map[int]bool{}
	for k, i := range pack.Keys {
		if i < 0 || i >= len(pack.Images) || !galleryKey.MatchString(k) {
			panic("invalid gallery index")
		}
		pair := pack.Images[i]
		if len(pair[1]) != 4096 || len(pair[0]) > 65535 || !webpHeader(pair[0]) {
			panic("invalid sticker")
		}
		index[k] = sticker{"catalog", pair[0], pair[1]}
		seen[i] = true
	}
	if len(seen) != len(pack.Images) {
		panic("incomplete catalog")
	}
	a.art = index
	a.gbCoverCount = len(seen)
}

func (a *App) automaticArt(sha, md5 string, size int64) sticker {
	if v, ok := a.art[sha]; ok {
		return v
	}
	if v, ok := a.art[md5+":"+str(size)]; ok {
		return v
	}
	return a.defaultArt
}
