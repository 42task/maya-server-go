package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

const gbHost = "pocket-gb-1251022382.cos.ap-nanjing.myqcloud.com"
const gbOrigin = "https://" + gbHost + "/gb/"

var gbNameRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,120}\.bin$`)
var gbOwnerPrefix = regexp.MustCompile(`^r1_[a-f0-9]{24}_$`)

// iNES images have a 16-byte header, an optional 512-byte trainer and
// 8 KiB banks. Their lengths never overlap the GB/GBC powers of two.
func fcSize(size int64) bool {
	return size >= 16400 && size <= 16+512+128*24576 && (size%8192 == 16 || size%8192 == 528)
}

func gbBytes(body M) int64 {
	var size int64
	switch n := body["bytes"].(type) {
	case int64:
		size = n
	case int:
		size = int64(n)
	default:
		size = gameInt(n)
	}
	if len(body) != 1 || (!fcSize(size) && (size < 32768 || size > 8388608 || size&(size-1) != 0)) {
		fail(422, "GB_INVALID_SIZE", "请选择容量正确的 GB、GBC 或 FC 卡带")
	}
	return size
}

func gbObject(source any) string {
	file, ok := strings.CutPrefix(text(source), gbOrigin)
	if !ok || !gbNameRE.MatchString(file) {
		fail(422, "GB_INVALID_GAME", "请核对卡带的 COS 对象地址")
	}
	return file
}

var fcMappers = []byte{
	0, 1, 2, 3, 4, 5, 7, 9, 10, 11, 13, 18, 19, 21, 22, 23, 24, 25, 26, 28, 29, 30, 32, 33, 34, 38,
	65, 66, 67, 69, 71, 75, 76, 78, 79, 80, 85, 87, 89, 93, 111, 118, 146, 163, 180, 206, 210, 232,
}

func checkFcHeader(header []byte, size int64) {
	invalid := func() { fail(422, "GB_INVALID_ROM", "请选择模拟器支持的标准 iNES 1.0 卡带") }
	if len(header) != 16 || string(header[:4]) != "NES\x1a" || header[7]&15 != 0 {
		invalid()
	}
	prg, chr, ram := header[4], header[5], header[8]
	mapper := (header[7] & 0xf0) | (header[6] >> 4)
	expected := 16 + int64(prg)*16384 + int64(chr)*8192
	if header[6]&4 != 0 {
		expected += 512
	}
	if expected != size || prg == 0 || prg&(prg-1) != 0 || chr&(chr-1) != 0 || ram&(ram-1) != 0 ||
		ram > 8 || (mapper == 0 && (prg > 2 || chr > 1)) || !slices.Contains(fcMappers, mapper) ||
		(header[6]&8 != 0 && mapper != 4) {
		invalid()
	}
}

func checkGbHeader(header []byte, size int64, sha string, raw bool) string {
	if raw && fcSize(size) {
		checkFcHeader(header, size)
		return "FC"
	}
	invalid := func() {
		fail(422, "GB_INVALID_ROM", "未通过 Game Boy 卡带标识、容量或卡带头校验，无法上传")
	}
	if len(header) != 80 || header[0x48] > 8 || 32768<<header[0x48] != size || header[0x49] > 5 {
		invalid()
	}
	bundled := size == 32768 && sha == "a3ba03c33710d004b40eeac7352dfd5edc372e15d765d4d44a9562b652fe16fc" && string(header[0x34:0x3c]) == "STAR HOP"
	if hash(string(header[4:0x34])) != "daf4cabdc852baa0291849203f0b41fd0b4ecd58e0d7aff4a509f5de4d7f9a2e" && !bundled {
		invalid()
	}
	if (header[0x43] == 0xc0 && !raw) || !slices.Contains([]byte{0, 1, 2, 3, 5, 6, 8, 9, 15, 16, 17, 18, 19, 25, 26, 27, 28, 29, 30}, header[0x47]) {
		fail(422, "GB_UNSUPPORTED_ROM", "该卡带类型或上传方式不受支持")
	}
	var sum byte
	for _, b := range header[0x34:0x4d] {
		sum -= b + 1
	}
	if sum != header[0x4d] {
		invalid()
	}
	if header[0x43] == 0xc0 || refluxRelease(sha) != 0 {
		return "GBC"
	}
	return "GB"
}

func (c *C) signGB(method, file string, size int64) M {
	defer func() {
		if recover() != nil {
			if method == "GET" {
				fail(503, "GB_READ_UNAVAILABLE", "暂时无法获取卡带下载授权")
			}
			fail(503, "GB_UPLOAD_UNAVAILABLE", "暂时无法获取上传授权，请稍后重试")
		}
	}()
	cred := c.role()
	now := time.Now().Unix()
	end := min(now+180, num(cred["ExpiredTime"])-30)
	if end-now < 60 {
		avatarOffline()
	}
	headers := map[string]string{"host": gbHost}
	if method == "PUT" {
		headers["content-length"] = str(size)
		headers["content-type"] = "application/octet-stream"
		headers["x-cos-forbid-overwrite"] = "true"
	}
	auth := cosAuth(cred, method, "gb/"+file, headers, fmt.Sprintf("%d;%d", now, end))
	result := M{"url": gbOrigin + file + "?" + auth + "&x-cos-security-token=" + cosEscape(text(cred["Token"]))}
	if method == "GET" {
		result["expiresIn"] = end - now
	}
	return result
}

func (c *C) gbRead(file string) M { return c.signGB("GET", gbObject(gbOrigin+file), 0) }

func (c *C) gbUpload(size int64, prefix string) M {
	gbBytes(M{"bytes": size})
	if prefix != "" && !gbOwnerPrefix.MatchString(prefix) {
		fail(422, "GB_INVALID_GAME", "卡带路径无效")
	}
	if !c.Storage {
		fail(503, "GB_UPLOAD_UNAVAILABLE", "当前环境未配置卡带上传服务")
	}
	return c.signGB("PUT", prefix+randomHex(20)+".bin", size)
}

// Read back from the fixed private bucket. Never trust a submitted digest or
// allocate an unbounded ROM buffer. Keep only the header and digests.
func (c *C) inspectGbObject(file string, size int64, seed string) M {
	gbBytes(M{"bytes": size})
	u := text(c.gbRead(file)["url"])
	unavailable := func() { fail(503, "GB_CHECK_UNAVAILABLE", "暂时无法核对云端卡带，请稍后重试") }
	req, err := http.NewRequestWithContext(c.Ctx, "GET", u, nil)
	must(err)
	res, err := c.HTTP.Do(req)
	if err != nil {
		unavailable()
	}
	defer res.Body.Close()
	if res.StatusCode == 404 {
		return nil
	}
	if res.StatusCode != 200 {
		unavailable()
	}
	if res.ContentLength != size {
		return nil
	}
	var r io.Reader = io.LimitReader(res.Body, size+1)
	if seed != "" {
		key, err := hex.DecodeString(seed)
		if err != nil || len(key) != 32 {
			unavailable()
		}
		defer clear(key)
		block, err := aes.NewCipher(key)
		must(err)
		r = &cipher.StreamReader{S: cipher.NewCTR(block, make([]byte, aes.BlockSize)), R: r}
	}
	md, sha, proof := md5.New(), sha256.New(), sha256.New()
	proof.Write([]byte{1})
	// Hash the complete plaintext, including any bytes before the GB header.
	// ReadFull handles COS chunks that split a header or the initial 256 bytes.
	r = io.TeeReader(r, io.MultiWriter(md, sha, proof))
	offset, length := 0x100, 80
	if fcSize(size) {
		offset, length = 0, 16
	}
	prefix := make([]byte, offset+length)
	if _, err = io.ReadFull(r, prefix); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil
		}
		unavailable()
	}
	n, err := io.Copy(io.Discard, r)
	if err != nil {
		unavailable()
	}
	if n+int64(len(prefix)) != size {
		return nil
	}
	actual := hex.EncodeToString(sha.Sum(nil))
	system := checkGbHeader(prefix[offset:], size, actual, seed == "")
	return M{"system": system, "md5": hex.EncodeToString(md.Sum(nil)), "sha": actual, "proofHash": hash(hex.EncodeToString(proof.Sum(nil)))}
}
