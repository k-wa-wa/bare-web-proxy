package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/css"
	"github.com/chromedp/chromedp"
)

// 実ブラウザで主文書・defer・非同期リソースの待機を区別する。
func TestRenderPage(t *testing.T) {
	pages := map[string]string{
		"/sync":          `<p>original</p><script src="/hang"></script>`,
		"/defer":         `<p>original</p><script defer src="/hang"></script>`,
		"/stop":          `<p>original</p><script>window.stop()</script>`,
		"/fetch":         `<p>loading</p><script type="module">fetch("/hang")</script>`,
		"/xhr":           `<p>loading</p><script>const x=new XMLHttpRequest();x.open("GET","/hang");x.send()</script>`,
		"/late-blocked":  `<body style="display:none" onload="setTimeout(()=>fetch('/analytics.gif').catch(()=>document.body.style.display='block'),60)">original</body>`,
		"/late-fetch":    `<body style="display:none" onload="setTimeout(()=>{fetch('/hang');document.body.style.display='block'},60)">loading</body>`,
		"/blocked":       `<p>original</p><script>fetch("/analytics.gif").catch(()=>{})</script>`,
		"/brief":         `<p>loading</p><script>fetch("/brief-text").then(r=>r.text()).then(t=>document.querySelector("p").textContent=t)</script>`,
		"/failed-fetch":  `<p>loading</p><script>fetch("/broken").then(r=>r.text())</script>`,
		"/fetched":       `<p>loading</p><script>const x=new XMLHttpRequest();x.open("GET","/text",false);x.send();document.querySelector("p").textContent=x.responseText</script>`,
		"/delayed":       `<script defer src="/slow.js"></script><p>loading</p>`,
		"/intent":        `<p>original</p><script>location.href="intent://open"</script>`,
		"/attachment":    `<body onload="location.href='/file'">original</body>`,
		"/no-content":    `<p>original</p><script>location.href="/empty"</script>`,
		"/double":        `<p>original</p><script>location.href="/hang";location.href="/final"</script>`,
		"/onload-double": `<body onload="location.href='/hang';location.href='/final'">original</body>`,
		"/to-broken":     `<p>original</p><script>location.href="/broken"</script>`,
		"/replace":       `<body><p>initial</p><script>location.replace("/final")</script></body>`,
		"/href":          `<body><script>location.href="/final"</script></body>`,
		"/head":          `<head><script>location.replace("/final")</script></head>`,
		"/onload":        `<body onload="location.replace('/final')">initial</body>`,
		"/chain":         `<body onload="location.replace('/href')">initial</body>`,
		"/hidden":        `<body style="display:none" onload="setTimeout(() => location.replace('/final'), 100)">initial</body>`,
		"/to-error":      `<script>location.replace("/error")</script>`,
		"/history":       `<script>history.replaceState(null, "", "/changed")</script><p>changed</p>`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if html, ok := pages[r.URL.Path]; ok {
			w.Header().Set("Cache-Control", "public, max-age=600")
			fmt.Fprint(w, html)
			return
		}
		switch r.URL.Path {
		case "/empty":
			w.WriteHeader(http.StatusNoContent)
		case "/file":
			w.Header().Set("Content-Disposition", "attachment; filename=test.txt")
			fmt.Fprint(w, "attachment")
		case "/broken", "/stream":
			fmt.Fprint(w, "<p>partial</p>")
			w.(http.Flusher).Flush()
			if r.URL.Path == "/broken" {
				panic(http.ErrAbortHandler)
			}
			<-r.Context().Done()
		case "/brief-text":
			time.Sleep(100 * time.Millisecond)
			fmt.Fprint(w, "brief result")
		case "/text":
			fmt.Fprint(w, "fetched")
		case "/slow.js":
			w.Header().Set("Content-Type", "application/javascript")
			time.Sleep(300 * time.Millisecond)
			fmt.Fprint(w, `document.querySelector("p").textContent+=" ready"`)
		case "/hang":
			<-r.Context().Done()
		case "/defer.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `document.querySelector("p").textContent="deferred"`)
		case "/error":
			http.Error(w, "error", http.StatusForbidden)
		case "/final":
			w.Header().Set("Cache-Control", "no-store")
			fmt.Fprint(w, `<p>destination</p>`)
		case "/cookie":
			w.Header().Set("Set-Cookie", "test=1")
			fmt.Fprint(w, "<p>cookie</p>")
		case "/async", "/frame", "/complete":
			w.Header().Set("Cache-Control", "public, max-age=600")
			fmt.Fprint(w, `<script defer src="/defer.js"></script><p>incomplete</p>`)
			if r.URL.Path == "/async" {
				fmt.Fprint(w, `<script async src="/hang"></script>`)
			}
			if r.URL.Path == "/frame" {
				fmt.Fprint(w, `<iframe src="/hang"></iframe>`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	allocator, stop := chromedp.NewExecAllocator(t.Context(), append(chromedp.DefaultExecAllocatorOptions[:], chromedp.NoSandbox)...)
	defer stop()
	browser, closeBrowser := chromedp.NewContext(allocator)
	defer closeBrowser()
	if err := chromedp.Run(browser); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path      string
		status    int
		content   string
		cacheable bool
	}{
		{"/sync", 200, "original", false},
		{"/defer", 200, "original", false},
		{"/stop", 200, "original", false},
		{"/fetch", 200, "loading", false},
		{"/xhr", 200, "loading", false},
		{"/late-blocked", 200, "original", true},
		{"/late-fetch", 200, "loading", false},
		{"/blocked", 200, "original", true},
		{"/brief", 200, "brief result", true},
		{"/failed-fetch", 200, "loading", false},
		{"/fetched", 200, "fetched", true},
		{"/delayed", 200, "loading ready", true},
		{"/intent", 200, "original", false},
		{"/attachment", 200, "original", false},
		{"/no-content", 200, "original", false},
		{"/double", 200, "destination", false},
		{"/onload-double", 200, "destination", false},
		{"/complete", 200, "deferred", true},
		{"/async", 200, "deferred", false},
		{"/frame", 200, "deferred", false},
		{"/replace", 200, "destination", false},
		{"/href", 200, "destination", false},
		{"/head", 200, "destination", false},
		{"/onload", 200, "destination", false},
		{"/chain", 200, "destination", false},
		{"/hidden", 200, "destination", false},
		{"/to-error", 403, "", false},
		{"/history", 200, "changed", false},
		{"/cookie", 200, "cookie", false},
		{"/error", 403, "", false},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
			tab, closeTab := chromedp.NewContext(browser)
			defer closeTab()
			ctx, cancel := context.WithTimeout(tab, 8*time.Second)
			defer cancel()
			result, err := renderPage(ctx, server.URL+tc.path, defaultUserAgent, false, false)
			if err != nil {
				t.Fatal(err)
			}
			if result.status != tc.status || !strings.Contains(result.html, tc.content) || (result.headers != nil) != tc.cacheable {
				t.Errorf("status=%d cacheable=%v html=%s", result.status, result.headers != nil, result.html)
			}
		})
	}
	for _, path := range []string{"/broken", "/to-broken", "/empty", "/file", "/hang", "/stream"} {
		t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
			tab, closeTab := chromedp.NewContext(browser)
			defer closeTab()
			timeout := 8 * time.Second
			want := reasonRenderFailed
			switch path {
			case "/hang":
				timeout = time.Second
				want = reasonRenderTimeout
			case "/stream":
				timeout = scriptWait + time.Second
				want = reasonRenderTimeout
			}
			ctx, cancel := context.WithTimeout(tab, timeout)
			defer cancel()
			_, err := renderPage(ctx, server.URL+path, defaultUserAgent, false, false)
			if err == nil {
				t.Fatal("unexpected success")
			}
			if reason, _, _ := classifyRenderError(err); reason != want {
				t.Errorf("got %v", err)
			}
		})
	}
}

type stylesheetExecutor struct{ last chan struct{} }

func (e stylesheetExecutor) Execute(ctx context.Context, method string, params, result any) error {
	id := params.(*css.GetStyleSheetTextParams).StyleSheetID
	switch id {
	case "first":
		select {
		case <-e.last:
		case <-ctx.Done():
			return ctx.Err()
		}
	case "missing":
		return errors.New("missing stylesheet")
	case "last":
		close(e.last)
	}
	result.(*css.GetStyleSheetTextReturns).Text = string(id)
	return nil
}

func TestFetchStylesheets(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ctx = cdp.WithExecutor(ctx, stylesheetExecutor{last: make(chan struct{})})
	texts, err := fetchStylesheets(ctx, []cdp.StyleSheetID{"first", "missing", "last"})
	if err == nil || err.Error() != "missing stylesheet" || !slices.Equal(texts, []string{"first", "", "last"}) {
		t.Fatalf("texts=%v err=%v", texts, err)
	}
}
