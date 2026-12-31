package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"io"
	"io/fs"
	"log"
	"maps"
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

const (
	gbBoxArtFile     = "gb-boxart.bin"
	gbBoxCount       = 2209
	gbBoxKeyCount    = 5204
	gbBoxHeaderLimit = 1 << 20
	gbMonoSize       = 4096
)

// Use pointers to distinguish null indices from the valid first image (0).
type galleryKeys map[string]*int
type galleryPair [2][]byte

func readBoxArt(f fs.File) (galleryKeys, []galleryPair) {
	info, err := f.Stat()
	must(err)
	const maxSize = gbBoxHeaderLimit + gbBoxCount*(65535+gbMonoSize) + sha256.Size
	if info.Size() < sha256.Size || info.Size() > maxSize {
		panic("invalid box art size")
	}
	// The file contains a newline-delimited JSON header, packed WebP/mono
	// pairs and a binary SHA-256 trailer. Read once, then share the backing
	// bytes across all keys without allocating per-thumbnail image buffers.
	data := make([]byte, info.Size())
	_, err = io.ReadFull(f, data)
	must(err)
	body := data[:len(data)-sha256.Size]
	digest := sha256.Sum256(body)
	if !bytes.Equal(digest[:], data[len(body):]) {
		panic("invalid box art checksum")
	}
	offset := bytes.IndexByte(body[:min(len(body), gbBoxHeaderLimit)], '\n') + 1
	var header struct {
		Version int
		Keys    galleryKeys
		Lengths []int
	}
	if offset < 2 || json.Unmarshal(body[:offset], &header) != nil || header.Version != 1 ||
		len(header.Lengths) != gbBoxCount || len(header.Keys) != gbBoxKeyCount {
		panic("invalid box art header")
	}
	images := make([]galleryPair, len(header.Lengths))
	for i, n := range header.Lengths {
		if n < 12 || n > 65535 || n+gbMonoSize > len(body)-offset {
			panic("invalid box art length")
		}
		mid, end := offset+n, offset+n+gbMonoSize
		images[i] = galleryPair{body[offset:mid:mid], body[mid:end:end]}
		offset = end
	}
	if offset != len(body) {
		panic("extra box art bytes")
	}
	return header.Keys, images
}

func readIllustrations(f fs.File) (galleryKeys, []galleryPair) {
	z, err := gzip.NewReader(f)
	must(err)
	defer z.Close()
	var pack struct {
		Version int
		Keys    galleryKeys
		Images  []galleryPair
	}
	data, err := io.ReadAll(io.LimitReader(z, (64<<20)+1))
	must(err)
	if len(data) > 64<<20 || json.Unmarshal(data, &pack) != nil || pack.Version != 2 || len(pack.Images) != 100 {
		panic("invalid catalog")
	}
	return pack.Keys, pack.Images
}

func (a *App) loadCoverIndex(files fs.FS, name string) {
	f, err := files.Open(name)
	if os.IsNotExist(err) {
		return
	}
	defer func() {
		if recover() != nil {
			log.Print("GB cover index unreadable: ", name)
		}
	}()
	must(err)
	defer f.Close()
	var keys galleryKeys
	var images []galleryPair
	if name == gbBoxArtFile {
		keys, images = readBoxArt(f)
	} else {
		keys, images = readIllustrations(f)
	}
	for _, pair := range images {
		if len(pair[1]) != gbMonoSize || len(pair[0]) < 12 || len(pair[0]) > 65535 || string(pair[0][8:12]) != "WEBP" {
			panic("invalid sticker")
		}
	}
	index := make(map[string]sticker, len(keys))
	seen := make(map[int]bool, len(images))
	for k, i := range keys {
		if i == nil || *i < 0 || *i >= len(images) || !galleryKey.MatchString(k) {
			panic("invalid gallery index")
		}
		pair := images[*i]
		index[k] = sticker{"catalog", pair[0], pair[1]}
		seen[*i] = true
	}
	if len(seen) != len(images) {
		panic("incomplete catalog")
	}
	// Publish only after full validation. Duplicate keys between packs count
	// towards each pack separately, as in the Node X-GB-Covers header.
	maps.Copy(a.art, index)
	a.gbCoverCount += len(images)
}

func (a *App) loadCoverIndexes(files fs.FS) {
	a.art = make(map[string]sticker)
	a.gbCoverCount = 0
	// Box art replaces illustrations for identical keys. Looking up SHA-256
	// before MD5:size still takes priority over the choice of pack.
	a.loadCoverIndex(files, "gb-gallery.json.gz")
	a.loadCoverIndex(files, gbBoxArtFile)
}

func (a *App) loadGallery() {
	fallback, err := os.ReadFile(filepath.Join(a.DatabaseDir, "gb-default.webp"))
	must(err)
	// Use the same packed fallback as Node. WebP decoders can round colors
	// differently near the four grayscale thresholds.
	mono, err := os.ReadFile(filepath.Join(a.DatabaseDir, "gb-default.mono"))
	must(err)
	if len(mono) != gbMonoSize {
		panic("invalid default cartridge thumbnail")
	}
	a.defaultArt = sticker{"default", fallback, mono}
	a.loadCoverIndexes(os.DirFS(a.DatabaseDir))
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
