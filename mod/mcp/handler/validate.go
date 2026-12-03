package handler

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

var (
	errNoTargets   = errors.New("至少提供一个查询目标")
	errTooMany     = fmt.Errorf("一次最多查询 %d 个目标", maxTargets)
	errEmptyTarget = errors.New("查询目标不能为空字符串")
)

var (
	phoneDigitsRe = regexp.MustCompile(`^\d{5,15}$`)
	uidRe         = regexp.MustCompile(`^\d{1,20}$`)
	cuidRe        = regexp.MustCompile(`^[0-9A-Z_-]{8,80}$`)
	schemeRe      = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)
)

// CheckTargets 校验目标列表的长度并去除空白，空字符串视为错误。
func CheckTargets(targets []string) ([]string, error) {
	if len(targets) == 0 {
		return nil, errNoTargets
	}
	if len(targets) > maxTargets {
		return nil, errTooMany
	}
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		t = strings.TrimSpace(t)
		if t == "" {
			return nil, errEmptyTarget
		}
		out = append(out, t)
	}
	return out, nil
}

// NormalizeUID 规范化百度账号 UID：只允许 1–20 位数字。
func NormalizeUID(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !uidRe.MatchString(s) {
		return "", fmt.Errorf("无效的百度账号 UID %q：应为纯数字", s)
	}
	return s, nil
}

// NormalizePhone 规范化手机号/座机号：去掉 +86 前缀、空格与连字符，只保留 5–15 位数字。
func NormalizePhone(s string) (string, error) {
	s = strings.TrimSpace(s)
	digits := keepDigits(strings.TrimPrefix(s, "+"))
	if len(digits) == 13 && strings.HasPrefix(digits, "86") {
		digits = digits[2:]
	}
	if !phoneDigitsRe.MatchString(digits) {
		return "", fmt.Errorf("无效的号码 %q：手机号应为 11 位，座机可带区号，如 010-12345678", s)
	}
	return digits, nil
}

func keepDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, s)
}

// NormalizeCUID 规范化 CUID：去掉 "|" 后缀，转大写，校验字符集与长度。
func NormalizeCUID(s string) (string, error) {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "|")
	s = strings.ToUpper(s)
	if !cuidRe.MatchString(s) {
		return "", fmt.Errorf("无效的 CUID %q：应为 8–80 位字母数字", s)
	}
	return s, nil
}

// NormalizeIP 规范化 IPv4/IPv6 地址，返回标准写法。
func NormalizeIP(s string) (string, error) {
	s = strings.TrimSpace(s)
	addr, err := netip.ParseAddr(s)
	if err != nil || addr.Zone() != "" {
		return "", fmt.Errorf("无效的 IP 地址 %q", s)
	}
	return addr.Unmap().String(), nil
}

// NormalizeURL 规范化待检测的 URL/域名：只接受 http/https，去除 fragments，没有协议时补 https://。
// 返回检测用的地址；输入中的空白、超长地址与其他协议视为无效。
func NormalizeURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) > 2048 || strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("无效的 URL %q", s)
	}
	raw := s
	if !schemeRe.MatchString(s) {
		if strings.Contains(s, "://") {
			return "", fmt.Errorf("无效的 URL %q：不支持的协议", raw)
		}
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("无效的 URL %q：缺少域名", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("无效的 URL %q：只支持 http/https", raw)
	}
	u.Fragment = ""
	return u.String(), nil
}

// HostOf 返回 URL 的主机名（小写，带端口）；不是合法 URL 时返回原字符串的小写形式。
func HostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.ToLower(raw)
	}
	return strings.ToLower(u.Host)
}
