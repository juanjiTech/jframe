package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"hash/crc32"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// newUUID 返回 uuid4 字符串，对应连接配置中的 `import uuid; _ = str(uuid.uuid4())`。
func newUUID() string {
	return uuid.NewString()
}

// pandoraTK 对应 PASS 用户画像（pandora）类数据源的 tk 参数：
// `str(zlib.crc32((ak + str(ts) + sk).encode('utf8')) & 0xffffffff)`，ts 为秒级时间戳。
// 返回 ts 与 tk。
func pandoraTK(ak, sk string) (ts, tk string) {
	return pandoraTKAt(ak, sk, time.Now().Unix())
}

// pandoraTKAt 是 pandoraTK 的确定性版本，ts（秒）由调用方指定，便于测试。
func pandoraTKAt(ak, sk string, ts int64) (tsStr, tk string) {
	tsStr = strconv.FormatInt(ts, 10)
	return tsStr, strconv.FormatUint(uint64(crc32.ChecksumIEEE([]byte(ak+tsStr+sk))), 10)
}

// haomaParams 对应数据管理 api.sec_risk_haoma（号码安全信息）的全部签名参数，与连接配置中的 python 参数一致：
//
//	ts   = 毫秒时间戳
//	data = {"createTime": ts, "msg": base64(AES-CBC(key=ak, iv=sk[:16], PKCS7(pad('{"phone":"<phone>"}'))))}
//	checkStr = md5(data[:50] + salt)
//	s = md5(''.join(k + v for k, v in sorted({"appkey": ak, "checkStr": checkStr, "tk": "ios", "auth_ver": "v3", "nonce": str(ts)})) + sk)
//
// 返回 target_url 占位符取值与请求体（即 data）。
func haomaParams(ak, sk, salt, phone string) (map[string]string, string, error) {
	return haomaParamsAt(ak, sk, salt, phone, time.Now().UnixMilli())
}

// haomaParamsAt 是 haomaParams 的确定性版本，ts 由调用方指定（毫秒），便于测试。
func haomaParamsAt(ak, sk, salt, phone string, ts int64) (map[string]string, string, error) {
	plain, err := jsonCompact(map[string]string{"phone": phone})
	if err != nil {
		return nil, "", err
	}
	block, err := aes.NewCipher([]byte(ak))
	if err != nil {
		return nil, "", err
	}
	if len(sk) < block.BlockSize() {
		return nil, "", errShortIV
	}
	iv := []byte(sk[:block.BlockSize()])
	padded := pkcs7Pad([]byte(plain), block.BlockSize())
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, padded)
	msg := base64.StdEncoding.EncodeToString(encrypted)

	tsStr := strconv.FormatInt(ts, 10)
	data, err := jsonCompact(struct {
		CreateTime int64  `json:"createTime"`
		Msg        string `json:"msg"`
	}{ts, msg})
	if err != nil {
		return nil, "", err
	}
	if len(data) < 50 {
		return nil, "", errShortData
	}
	checkStr := md5Hex(data[:50] + salt)
	// Python sorted() 按 key 排序：appkey, auth_ver, checkStr, nonce, tk。
	sign := md5Hex("appkey" + ak + "auth_ver" + "v3" + "checkStr" + checkStr + "nonce" + tsStr + "tk" + "ios" + sk)
	return map[string]string{"ak": ak, "ts": tsStr, "checkStr": checkStr, "s": sign}, data, nil
}

var (
	errShortIV   = errorString("haoma sk is shorter than AES block size")
	errShortData = errorString("haoma request body is shorter than 50 bytes")
)

type errorString string

func (e errorString) Error() string { return string(e) }

// jsonCompact 与 Python json.dumps(separators=(',', ':')) 一致：无空格；map 按 key 排序。
func jsonCompact(v any) (string, error) {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// pkcs7Pad 按 PKCS#7 填充。
func pkcs7Pad(b []byte, size int) []byte {
	n := size - len(b)%size
	out := make([]byte, len(b)+n)
	copy(out, b)
	for i := len(b); i < len(out); i++ {
		out[i] = byte(n)
	}
	return out
}
