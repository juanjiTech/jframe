package api

import "testing"

// 参考值由数据管理连接配置中的 Python 代码在本地计算得到（见 /datasource/info 中各数据源的 params）。
func TestHaomaParamsAt(t *testing.T) {
	ak := "0123456789abcdef01234567"             // 24 字节 → AES-192
	sk := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJ" // 40 字节，iv 取前 16 字节
	salt := "SALTSALTSALTSALTSALTSALTSALTSALT"   // 32 字节
	values, body, err := haomaParamsAt(ak, sk, salt, "13800138000", 1700000000123)
	if err != nil {
		t.Fatal(err)
	}
	wantBody := `{"createTime":1700000000123,"msg":"kbZdaUg66IgqbTQSXeG2lYP/PLICer32G6i4k0iXXBI="}`
	if body != wantBody {
		t.Fatalf("body mismatch:\n got %s\nwant %s", body, wantBody)
	}
	want := map[string]string{
		"ak": ak, "ts": "1700000000123",
		"checkStr": "33c1792dee54af6bc3afffbc3e0912e8",
		"s":        "91217183ec37405d83442a497852abbb",
	}
	for k, v := range want {
		if values[k] != v {
			t.Errorf("%s = %q, want %q", k, values[k], v)
		}
	}
}

func TestHaomaParamsAtRejectsShortSK(t *testing.T) {
	if _, _, err := haomaParamsAt("0123456789abcdef", "short", "salt", "1", 1); err == nil {
		t.Fatal("expected error for sk shorter than AES block size")
	}
}

func TestPandoraTKAt(t *testing.T) {
	ts, tk := pandoraTKAt("ak", "sk", 1700000000)
	if ts != "1700000000" || tk != "1670107819" {
		t.Fatalf("got ts=%s tk=%s, want ts=1700000000 tk=1670107819", ts, tk)
	}
}

func TestMD5Hex(t *testing.T) {
	if got := md5Hex("ak1700000000sk"); got != "c0b1f1a3ee66110650dfd0e14f03c69b" {
		t.Fatalf("md5Hex = %s", got)
	}
}

func TestPKCS7Pad(t *testing.T) {
	cases := map[string][]byte{
		"abc":              {0x61, 0x62, 0x63, 13, 13, 13, 13, 13, 13, 13, 13, 13, 13, 13, 13, 13},
		"0123456789abcdef": {0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x61, 0x62, 0x63, 0x64, 0x65, 0x66, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16},
	}
	for in, want := range cases {
		got := pkcs7Pad([]byte(in), 16)
		if string(got) != string(want) {
			t.Errorf("pkcs7Pad(%q) = %x, want %x", in, got, want)
		}
	}
}

func TestJSONCompactMatchesPython(t *testing.T) {
	// Python: json.dumps({"a": "<&>", "b": 1}, separators=(',', ':')) → {"a":"<&>","b":1}（不转义 HTML 字符）
	got, err := jsonCompact(map[string]any{"b": 1, "a": "<&>"})
	if err != nil {
		t.Fatal(err)
	}
	if got != `{"a":"<&>","b":1}` {
		t.Fatalf("jsonCompact = %s", got)
	}
}
