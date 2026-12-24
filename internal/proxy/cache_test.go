package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCacheSeconds(t *testing.T) {
	for _, tc := range []struct {
		control, age string
		want         int
	}{
		{"public, max-age=600", "10", 300}, {"max-age=80", "25", 55}, {"max-age=80", "85", 0}, {"public", "", 0},
		{"private; max-age=0", "", 0}, {"public, max-age=0, s-maxage=900", "", 0}, {"max-age=60, no-store", "", 0}, {"no-cache, max-age=60", "", 0}, {"private, max-age=300", "", 0}, {"max-age=30, max-age=60", "", 0}, {"max-age=300", "bad", 0},
	} {
		if got := cacheSeconds(http.Header{"Cache-Control": {tc.control}, "Age": {tc.age}}); got != tc.want {
			t.Errorf("%s age %s: %d", tc.control, tc.age, got)
		}
	}
}

func TestCacheExclusions(t *testing.T) {
	h := http.Header{"Cache-Control": {"public, max-age=600"}}
	r := httptest.NewRequest("GET", "/proxy?url=https://example.org/", nil)
	for _, target := range []string{"https://example.org/login", "https://example.org/?q=test", "https://example.org/docs/../account", "https://user@example.org/", "http://example.org/", "https://127.0.0.1/", "https://example.org/#secret"} {
		if pageCacheSeconds(r, target, h) != 0 {
			t.Errorf("cached %s", target)
		}
	}
	for _, name := range []string{"Set-Cookie", "Vary", "Pragma", "WWW-Authenticate"} {
		dirty := h.Clone()
		dirty.Set(name, "*")
		if cacheSeconds(dirty) != 0 {
			t.Errorf("cached %s", name)
		}
	}
	for _, name := range []string{"Cookie", "Authorization", "X-Program-Mode"} {
		req := r.Clone(r.Context())
		req.Header.Set(name, "true")
		if pageCacheSeconds(req, "https://example.org/", h) != 0 {
			t.Errorf("cached %s", name)
		}
	}
}

func TestVersionedAssets(t *testing.T) {
	h := &Handler{assetMap: map[string]assetEntry{"toolbar.js": {etag: "abc"}, "reader.css": {etag: "xyz"}}}
	for _, name := range []string{"reader.css", "toolbar.js"} {
		path := h.assetURL(name)
		for _, u := range []string{path, strings.Split(path, "?")[0], path + "old"} {
			w := httptest.NewRecorder()
			h.HandleAssets(w, httptest.NewRequest("GET", u, nil))
			if strings.Contains(w.Header().Get("Cache-Control"), "immutable") != (path == u) {
				t.Error(u, w.Header())
			}
		}
	}
	raw := `<html><head><base href="https://example.org/"><link rel="preload" href="img"><link rel="prefetch" href="data"><meta http-equiv="refresh" content="1"></head><body style="color:blue">本文</body></html>`
	out, err := h.processHTML(raw, "https://example.com", []stylesheet{{text: "body{color:red}"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"<base", "preload", "prefetch", "refresh"} {
		if strings.Contains(out, s) {
			t.Error(s, out)
		}
	}
	for _, s := range []string{"toolbar.js?v=abc", "reader.css?v=xyz", "本文", "color:red", "color:blue"} {
		if !strings.Contains(out, s) {
			t.Error(s, out)
		}
	}
}

func TestPageCache(t *testing.T) {
	for _, tc := range []struct {
		path, control string
		want          int
	}{
		{"/", "public, max-age=0, s-maxage=900", 300},
		{"/ja/docs/Web/JavaScript", "public, max-age=3600", 300},
		{"/author/articles/a", "public", 300},
		{"/2026/12/article.html", "", 300},
		{"/news/story", "max-age=60", 60},
		{"/account/details", "", 0},
		{"/auth/token/foo", "public", 0},
		{"/", "public, max-age=0, must-revalidate", 0},
		{"/", "no-store, public", 0},
		{"/", "no-cache", 0},
		{"/", "private", 0},
	} {
		target := "https://example.org" + tc.path
		r := httptest.NewRequest("GET", "/proxy?url="+target, nil)
		h := make(http.Header)
		if tc.control != "" {
			h.Set("Cache-Control", tc.control)
		}
		if got := pageCacheSeconds(r, target, h); got != tc.want {
			t.Errorf("%s %s: %d", tc.path, tc.control, got)
		}
		if pageCacheSeconds(r, target, nil) != 0 {
			t.Fatal("missing response headers were cached")
		}
	}
}

func TestSamePage(t *testing.T) {
	for _, tc := range []struct {
		target, final string
		want          bool
	}{
		{"https://example.org", "https://example.org/", true},
		{"http://example.org", "https://example.org/", true},
		{"http://example.org/blog/test", "https://example.org/blog/test", true},
		{"http://example.org", "https://other.org/", false},
		{"https://example.org/", "https://example.org/login", false},
		{"https://example.org/", "https://example.org/?token=test", false},
		{"https://example.org/", "http://example.org/", false},
	} {
		if samePage(tc.target, tc.final) != tc.want {
			t.Errorf("%s -> %s", tc.target, tc.final)
		}
	}
}
