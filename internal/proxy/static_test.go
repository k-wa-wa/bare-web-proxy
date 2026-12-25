package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const wikiArticle = `<html class="client-nojs"><head>
<link rel="stylesheet" href="/w/load.php?lang=ja&amp;modules=skins.minerva.styles&amp;only=styles&amp;skin=minerva">
<script src="/w/load.php?lang=ja&amp;modules=startup&amp;only=scripts&amp;raw=1&amp;skin=minerva"></script>
</head><body class="skin-minerva ns-0 action-view"><main id="content">
<h1 id="firstHeading">見出し</h1><div id="mw-content-text"><div class="mw-parser-output">
<section data-mw-section-id="0"><style data-mw-deduplicate="1">p{color:red}</style><p>本文<a href="/wiki/B">次へ</a></p></section>
</div></div></main></body></html>`

const newsPage = `<html op="news"><head><link rel="stylesheet" href="news.css?v1"></head>
<body><div id="hnmain"><div class="athing submission"><span class="titleline"><a href="item?id=1">記事</a></span></div></div></body>
<script src="hn.js?v1"></script></html>`

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDirectScope(t *testing.T) {
	for _, target := range []string{newsOrigin + "/login", newsOrigin + "/item?id=1", newsOrigin + "/?q=foo", newsOrigin + ".invalid/", wikiOrigin + "/wiki/Special%3AExample", wikiOrigin + "/wiki/A?action=edit", wikiOrigin + "/wiki/%2F", wikiOrigin + "/wiki/..", "https://ja.wikipedia.org@localhost/wiki/A", "https://zenn.dev/"} {
		if op := staticTemplate(target, "Mobile"); op != "" {
			t.Errorf("%s matched %s", target, op)
		}
	}
	if staticTemplate(wikiOrigin+"/wiki/A", "Desktop") != "" {
		t.Error("desktop template")
	}
	for _, ip := range []string{"::1", "::ffff:127.0.0.1", "10.0.0.1", "100.64.1.1", "169.254.169.254", "fc00::1", "fe80::1"} {
		if publicAddress(netip.MustParseAddr(ip)) {
			t.Errorf("allowed %s", ip)
		}
	}
}

func TestDirectTemplate(t *testing.T) {
	paths, inline, err := staticStyles(wikiArticle, "minerva")
	if err != nil || len(paths) != 1 || !strings.HasPrefix(paths[0], wikiOrigin+"/w/load.php?") || len(inline) != 1 {
		t.Fatalf("styles: %v, %v, %v", paths, inline, err)
	}
	for _, raw := range []string{strings.TrimSuffix(wikiArticle, "</html>"), strings.Replace(wikiArticle, "ns-0", "ns-1", 1), strings.Replace(wikiArticle, "<p>", "<span>", 1), strings.Replace(wikiArticle, "/w/load.php", "//example.org/style", 1), strings.Replace(wikiArticle, "</body>", "<script>loadArticle()</script></body>", 1)} {
		if _, _, err := staticStyles(raw, "minerva"); err == nil {
			t.Errorf("accepted changed article: %s", raw)
		}
	}
}

func TestDirectRequests(t *testing.T) {
	h := NewHandler(context.Background())
	var cssCount int
	h.static.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		kind, body := "text/html", newsPage
		if r.URL.Path == "/news.css" {
			cssCount++
			kind, body = "text/css", ".title{color:red}"
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind + "; charset=utf-8"}, "Cache-Control": {"public, max-age=600"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	for _, mode := range []string{"true", "", "", "reload"} {
		r := httptest.NewRequest("GET", "/proxy?url="+newsOrigin+"/", nil)
		if mode == "reload" {
			r.Header.Set("Cache-Control", "max-age=0")
		} else {
			r.Header.Set("X-Program-Mode", mode)
		}
		w := httptest.NewRecorder()
		h.HandleProxy(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "記事") {
			t.Fatal(w.Code, w.Body)
		}
		if mode == "true" {
			if cssCount != 0 || !strings.Contains(w.Body.String(), `href="item?id=1"`) || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("unexpected program mode response")
			}
		} else if !strings.Contains(w.Body.String(), ".title{color:red}") || !strings.Contains(w.Body.String(), `href="/proxy?url=`) || w.Header().Get("Cache-Control") != "private, max-age=300" || !strings.Contains(w.Header().Get("Vary"), "X-Program-Mode") {
			t.Fatalf("unexpected browser response: %v %s", w.Header(), w.Body)
		}
	}
	if cssCount != 2 {
		t.Fatalf("CSS requests = %d", cssCount)
	}
}

func TestDirectFailure(t *testing.T) {
	for _, tc := range []struct {
		status   int
		header   http.Header
		fallback bool
	}{
		{200, nil, true},
		{302, nil, true},
		{403, nil, true},
		{419, nil, true},
		{403, http.Header{"Www-Authenticate": {"Basic"}}, false},
		{419, http.Header{"Retry-After": {"120"}}, false},
		{401, nil, false},
		{404, nil, false},
		{429, nil, false},
		{503, nil, false},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			h := NewHandler(t.Context())
			calls := 0
			h.static.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				headers := http.Header{"Content-Type": {"text/html; charset=utf-8"}, "Location": {"http://127.0.0.1/"}}
				for k, v := range tc.header {
					headers[k] = v
				}
				return &http.Response{StatusCode: tc.status, Header: headers, Body: io.NopCloser(strings.NewReader("incomplete"))}, nil
			})
			if tc.fallback {
				for _, reload := range []bool{false, false, true} {
					if _, ok := h.static.try(t.Context(), newsOrigin, "Mobile", false, reload); ok {
						t.Fatalf("accepted %d", tc.status)
					}
				}
			} else {
				w := httptest.NewRecorder()
				h.HandleProxy(w, httptest.NewRequest("GET", "/proxy?url="+newsOrigin, nil))
				var failure errorResponse
				if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || w.Code != 502 || failure.Reason != reasonRenderBlocked || failure.Status != tc.status || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatal(w.Code, w.Body)
				}
			}
			if calls != 1 {
				t.Errorf("status %d: %d calls", tc.status, calls)
			}
		})
	}
}

func TestDirectFailureAtCapacity(t *testing.T) {
	h := NewHandler(t.Context())
	now := time.Now()
	for i := range 256 {
		h.static.retryAfter[[32]byte{byte(i)}] = now.Add(time.Minute + time.Duration(i)*time.Second)
	}
	calls := 0
	h.static.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 419, Body: http.NoBody}, nil
	})
	for range 2 {
		if _, ok := h.static.try(t.Context(), newsOrigin, "Mobile", false, false); ok {
			t.Fatal("expected Chrome")
		}
	}
	if _, exists := h.static.retryAfter[[32]byte{}]; exists || calls != 1 || len(h.static.retryAfter) != 256 {
		t.Fatalf("oldest=%v calls=%d size=%d", exists, calls, len(h.static.retryAfter))
	}
}

func TestDirectFailureIsPerURL(t *testing.T) {
	for _, bad := range []string{"redirect", "oversize", "mismatch"} {
		t.Run(bad, func(t *testing.T) {
			h := NewHandler(context.Background())
			calls := 0
			h.static.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				status, body := 200, wikiArticle
				if r.URL.Path == "/wiki/"+bad {
					switch bad {
					case "redirect":
						status = 301
					case "oversize":
						body = strings.Repeat(" ", 2<<20) + body
					case "mismatch":
						body = newsPage
					}
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}, "Location": {wikiOrigin + "/wiki/Go"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			for _, name := range []string{"Go", bad, bad, "Python", "Go"} {
				if _, ok := h.static.try(t.Context(), wikiOrigin+"/wiki/"+name, "Mobile", true, false); ok != (name != bad) {
					t.Errorf("%s direct=%v", name, ok)
				}
			}
			if calls != 4 {
				t.Errorf("calls=%d", calls)
			}
		})
	}
}

func TestDirectRejectsConditionalCSS(t *testing.T) {
	news := strings.Replace(newsPage, "<link ", `<link media="print" `, 1)
	wiki := strings.Replace(wikiArticle, "<style ", `<style media="screen" `, 1)
	for op, raw := range map[string]string{"news": news, "minerva": wiki} {
		if _, _, err := staticStyles(raw, op); err == nil {
			t.Errorf("%s: accepted conditional stylesheet", op)
		}
	}
}

func TestSchemalessDirect(t *testing.T) {
	for _, tc := range []struct{ query, ua, want string }{
		{"news.ycombinator.com", "Mobile", newsOrigin},
		{"news.ycombinator.com/news", "Desktop", newsOrigin + "/news"},
		{"ja.wikipedia.org/wiki/Python", "Mobile", wikiOrigin + "/wiki/Python"},
		{"ja.wikipedia.org/wiki/Python", "Desktop", "http://ja.wikipedia.org/wiki/Python"},
		{"news.ycombinator.com/login", "Mobile", "http://news.ycombinator.com/login"},
		{"news.ycombinator.com.invalid", "Mobile", "http://news.ycombinator.com.invalid"},
		{"http://news.ycombinator.com", "Mobile", "http://news.ycombinator.com"},
	} {
		req := httptest.NewRequest("GET", "/proxy?q="+tc.query, nil)
		req.Header.Set("User-Agent", tc.ua)
		got, err := parseTargetURL(req)
		if err != nil || got != tc.want {
			t.Errorf("%q: got %q, want %q, err=%v", tc.query, got, tc.want, err)
		}
	}
}

func TestDirectHeaderTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHandler(t.Context())
		calls := 0
		h.static.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			body := wikiArticle
			if r.URL.Host == "news.ycombinator.com" {
				body = newsPage
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		try := func(target string) (renderResult, bool) {
			return h.static.try(t.Context(), target, "Mobile", true, true)
		}
		first, ok := try(wikiOrigin + "/wiki/Go")
		if ok || first.route != "direct" || first.renderTime != directHeaderWait || first.renderTime >= time.Second {
			t.Fatalf("timeout: direct=%v result=%+v", ok, first)
		}
		if next, ok := try(wikiOrigin + "/wiki/Python"); ok || next.route != "" || calls != 1 {
			t.Fatal("別記事の再読み込みで休止中のホストに再接続した")
		}
		if _, ok := try(newsOrigin); !ok {
			t.Fatal("無関係なホストまで休止した")
		}
		time.Sleep(directTimeoutPause)
		if _, ok := try(wikiOrigin + "/wiki/Go"); !ok || calls != 3 {
			t.Fatal("休止終了後も直接取得できない")
		}
	})
}

func TestDirectBodyAfterHeaderDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHandler(t.Context())
		h.static.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			reader, writer := io.Pipe()
			go func() {
				defer writer.Close()
				time.Sleep(directHeaderWait + time.Millisecond)
				if err := r.Context().Err(); err != nil {
					writer.CloseWithError(err)
					return
				}
				io.WriteString(writer, newsPage)
			}()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}}, Body: reader}, nil
		})
		if _, ok := h.static.try(t.Context(), newsOrigin, "Mobile", true, false); !ok {
			t.Fatal("応答開始の期限で本文の読み込みまで中断した")
		}
	})
}
