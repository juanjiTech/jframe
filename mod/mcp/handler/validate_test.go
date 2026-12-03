package handler

import (
	"strings"
	"testing"
	"time"

	"github.com/juanjiTech/jframe/mod/secRiskDatasource/api"
)

func TestCheckTargets(t *testing.T) {
	got, err := CheckTargets([]string{" a ", "b"})
	if err != nil || len(got) != 2 || got[0] != "a" {
		t.Fatalf("CheckTargets = %q, %v", got, err)
	}
	if _, err := CheckTargets(nil); err == nil {
		t.Fatal("empty list should fail")
	}
	if _, err := CheckTargets([]string{"a", ""}); err == nil {
		t.Fatal("empty target should fail")
	}
	many := make([]string, maxTargets+1)
	for i := range many {
		many[i] = "x"
	}
	if _, err := CheckTargets(many); err == nil || !strings.Contains(err.Error(), "20") {
		t.Fatalf("too many targets: %v", err)
	}
}

func TestNormalizeUID(t *testing.T) {
	if got, err := NormalizeUID(" 1000000001 "); err != nil || got != "1000000001" {
		t.Fatalf("NormalizeUID = %q, %v", got, err)
	}
	for _, bad := range []string{"", "abc", "12 3", "1e5"} {
		if _, err := NormalizeUID(bad); err == nil {
			t.Errorf("NormalizeUID(%q) should fail", bad)
		}
	}
}

func TestNormalizePhone(t *testing.T) {
	cases := map[string]string{
		"13800138000":    "13800138000",
		" 138-0013-8000": "13800138000",
		"+8613800138000": "13800138000",
		"010-12345678":   "01012345678",
		"400-100-1000":   "4001001000",
	}
	for in, want := range cases {
		got, err := NormalizePhone(in)
		if err != nil || got != want {
			t.Errorf("NormalizePhone(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "123", "abc", strings.Repeat("1", 16)} {
		if _, err := NormalizePhone(bad); err == nil {
			t.Errorf("NormalizePhone(%q) should fail", bad)
		}
	}
}

func TestNormalizeCUID(t *testing.T) {
	got, err := NormalizeCUID("5a7437ab8e09ef525f2316dfac44ac06|3")
	if err != nil || got != "5A7437AB8E09EF525F2316DFAC44AC06" {
		t.Fatalf("NormalizeCUID = %q, %v", got, err)
	}
	for _, bad := range []string{"", "short", "has space in it", "中文设备标识"} {
		if _, err := NormalizeCUID(bad); err == nil {
			t.Errorf("NormalizeCUID(%q) should fail", bad)
		}
	}
}

func TestNormalizeIP(t *testing.T) {
	cases := map[string]string{
		"1.1.1.1":                "1.1.1.1",
		"::ffff:1.1.1.1":         "1.1.1.1",
		"2001:db8::1":            "2001:db8::1",
		"2001:0db8:0000:0000::1": "2001:db8::1",
	}
	for in, want := range cases {
		got, err := NormalizeIP(in)
		if err != nil || got != want {
			t.Errorf("NormalizeIP(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "1.1.1.256", "fe80::1%eth0", "example.com"} {
		if _, err := NormalizeIP(bad); err == nil {
			t.Errorf("NormalizeIP(%q) should fail", bad)
		}
	}
}

func TestNormalizeURL(t *testing.T) {
	cases := map[string]string{
		"example.com":               "https://example.com",
		"example.com/a/b?x=1#frag":  "https://example.com/a/b?x=1",
		"http://example.com:8080/p": "http://example.com:8080/p",
		"HTTPS://Example.COM/P":     "https://Example.COM/P",
	}
	for in, want := range cases {
		got, err := NormalizeURL(in)
		if err != nil || got != want {
			t.Errorf("NormalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "ftp://example.com", "https://", "has space.com", "javascript:alert(1)", strings.Repeat("a", 2049) + ".com"} {
		if _, err := NormalizeURL(bad); err == nil {
			t.Errorf("NormalizeURL(%q) should fail", bad)
		}
	}
}

func TestHostOf(t *testing.T) {
	if got := HostOf("https://Example.com:8443/path"); got != "example.com:8443" {
		t.Fatalf("HostOf = %q", got)
	}
	if got := HostOf("not a url"); got != "not a url" {
		t.Fatalf("HostOf raw = %q", got)
	}
}

func TestFailedSources(t *testing.T) {
	errs := map[string]string{"b": "x", "a": "y", "c": "z"}
	if got := FailedSources(errs, "c"); got != "a、b" {
		t.Fatalf("FailedSources = %q", got)
	}
	if got := FailedSources(nil); got != "" {
		t.Fatalf("FailedSources(nil) = %q", got)
	}
}

func TestActiveBlack(t *testing.T) {
	future := time.Now().In(api.CST).AddDate(1, 0, 0).Format("2006-01-02 15:04:05")
	past := time.Now().In(api.CST).AddDate(-1, 0, 0).Format("2006-01-02 15:04:05")
	records := []api.HTJRecord{
		{Attr: "black", Level: "H", Deadline: future},
		{Attr: "black", Level: "m", Deadline: future},
		{Attr: "black", Level: "L", Deadline: past},
		{Attr: "white", Level: "H", Deadline: future},
		{Attr: "black", Level: "L", Deadline: "bad time"},
	}
	active, levels := ActiveBlack(records)
	if active != 2 || levels["H"] != 1 || levels["M"] != 1 || levels["L"] != 0 {
		t.Fatalf("ActiveBlack = %d, %v", active, levels)
	}
}
