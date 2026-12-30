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
	if len(body) != 1 || size < 32768 || size > 8388608 || size&(size-1) != 0 {
		fail(422, "GB_INVALID_SIZE", "请选择容量正确的 GB 卡带")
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

func checkGbHeader(header []byte, size int64, sha string) {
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
	if (header[0x43] == 0xc0 && refluxRelease(sha) != size) || !slices.Contains([]byte{0, 1, 2, 3, 5, 6, 8, 9, 15, 16, 17, 18, 19, 25, 26, 27, 28, 29, 30}, header[0x47]) {
		fail(422, "GB_UNSUPPORTED_ROM", "请选择兼容黑白 Game Boy 且模拟器支持的卡带")
	}
	var sum byte
	for _, b := range header[0x34:0x4d] {
		sum -= b + 1
	}
	if sum != header[0x4d] {
		invalid()
	}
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
// allocate an unbounded ROM buffer. Keep only the 80-byte header and digests.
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
	writer := io.MultiWriter(md, sha, proof)
	header := make([]byte, 0x150)
	if _, err = io.ReadFull(r, header); err != nil {
		unavailable()
	}
	_, err = writer.Write(header)
	must(err)
	n, err := io.Copy(writer, r)
	if err != nil {
		unavailable()
	}
	if n+int64(len(header)) != size {
		return nil
	}
	actual := hex.EncodeToString(sha.Sum(nil))
	checkGbHeader(header[256:], size, actual)
	return M{"md5": hex.EncodeToString(md.Sum(nil)), "sha": actual, "proofHash": hash(hex.EncodeToString(proof.Sum(nil)))}
}
