package proxy

import (
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func isPublic(h http.Header) bool {
	for _, directive := range strings.Split(strings.Join(h.Values("Cache-Control"), ","), ",") {
		if strings.EqualFold(strings.TrimSpace(directive), "public") {
			return true
		}
	}
	return false
}

// サーバーが共有する静的 CSS には、明示された有効期間だけを使う。
func cacheSeconds(h http.Header) int { return lifetimeSeconds(h, false) }

func lifetimeSeconds(h http.Header, page bool) int {
	if h == nil {
		return 0
	}

	if h.Get("Set-Cookie") != "" || h.Get("Pragma") != "" || h.Get("WWW-Authenticate") != "" {
		return 0
	}
	for _, v := range strings.Split(strings.ToLower(strings.Join(h.Values("Vary"), ",")), ",") {
		switch strings.TrimSpace(v) {
		case "", "accept-encoding", "user-agent":
		default:
			return 0
		}
	}
	lifetime := -1
	mustRevalidate := false
	for _, part := range strings.FieldsFunc(strings.Join(h.Values("Cache-Control"), ","), func(c rune) bool { return c == ',' || c == '\n' }) {
		key, value, _ := strings.Cut(strings.ToLower(strings.TrimSpace(part)), "=")
		switch key {
		case "public", "immutable", "s-maxage", "stale-while-revalidate", "stale-if-error":
		case "must-revalidate":
			mustRevalidate = true
		case "max-age":
			n, err := strconv.Atoi(value)
			if err != nil || lifetime != -1 || n < 0 {
				return 0
			}
			lifetime = n
		default:
			return 0
		}
	}
	if lifetime < 1 {
		// 公開ページの加工結果だけを端末内で短時間再利用する。
		if !page || mustRevalidate || h.Get("Expires") != "" || (h.Get("Cache-Control") != "" && !isPublic(h)) {
			return 0
		}
		return 300
	}
	age := 0
	if v := h.Get("Age"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return 0
		}
		age = n
	}
	if v := h.Get("Date"); v != "" {
		date, err := http.ParseTime(v)
		if err != nil {
			return 0
		}
		age = max(age, int(time.Since(date).Seconds()))
	}
	return max(0, min(300, lifetime-age))
}

// URL の自動補完と同一ホストの HTTPS 昇格だけを許す。
func samePage(target, final string) bool {
	a, err := url.Parse(target)
	if err != nil {
		return false
	}
	b, err := url.Parse(final)
	if err != nil {
		return false
	}
	if a.Scheme == "http" && b.Scheme == "https" {
		a.Scheme = "https"
	}
	if a.Path == "" {
		a.Path = "/"
	}
	if b.Path == "" {
		b.Path = "/"
	}
	a.Host = strings.ToLower(a.Host)
	b.Host = strings.ToLower(b.Host)
	return a.String() == b.String()
}

var sensitivePath = regexp.MustCompile(`(?i)(^|[/._-])(account|accounts|admin|auth|oauth2?|callback|checkout|cart|dashboard|inbox|login|logout|me|my|password|private|profile|reset|session|settings|sign-?in|sign-?up|token|verify)([/._-]|$)`)

// 検索、資格情報、任意のクエリや非公開のパスを対象外にする。
func pageCacheSeconds(r *http.Request, target string, h http.Header) int {
	if r.Method != http.MethodGet || isProgramMode(r) || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" ||
		strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-store") {
		return 0
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery || !strings.Contains(u.Hostname(), ".") {
		return 0
	}
	if _, err := netip.ParseAddr(u.Hostname()); err == nil {
		return 0
	}
	if strings.Contains(u.Path, "..") || strings.ContainsAny(u.Path, ";@?\\") {
		return 0
	}
	if len(r.URL.Query()) != 1 || len(r.URL.Query()["q"])+len(r.URL.Query()["url"]) != 1 {
		return 0
	}
	if sensitivePath.MatchString(u.Path) {
		return 0
	}
	return lifetimeSeconds(h, true)
}
