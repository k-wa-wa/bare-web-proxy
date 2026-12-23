package proxy

import (
	"net/http"
	"net/netip"
	"net/url"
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

// 明示的な有効期間を超えて保存しない。解釈できない指示も保存対象から外す。
func cacheSeconds(h http.Header) int {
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
	for _, part := range strings.FieldsFunc(strings.Join(h.Values("Cache-Control"), ","), func(c rune) bool { return c == ',' || c == '\n' }) {
		key, value, _ := strings.Cut(strings.ToLower(strings.TrimSpace(part)), "=")
		switch key {
		case "public", "immutable", "s-maxage", "stale-while-revalidate", "stale-if-error", "must-revalidate":
		case "max-age":
			n, err := strconv.Atoi(value)
			if err != nil || lifetime != -1 || n <= 0 {
				return 0
			}
			lifetime = n
		default:
			return 0
		}
	}
	if lifetime < 1 {
		return 0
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
	switch {
	case u.Path == "", u.Path == "/", strings.HasPrefix(u.Path, "/examples/"):
	case strings.HasPrefix(u.Path, "/wiki/"), strings.HasPrefix(u.Path, "/blog/"), strings.HasPrefix(u.Path, "/articles/"), strings.HasPrefix(u.Path, "/docs/"):
		if !isPublic(h) {
			return 0
		}
	default:
		return 0
	}
	return cacheSeconds(h)
}
