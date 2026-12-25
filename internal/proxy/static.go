package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
)

// 検証済みのテンプレートだけを別記事にも適用する。未知の URL は試しに取得しない。
const newsOrigin = "https://news.ycombinator.com"
const wikiOrigin = "https://ja.wikipedia.org"

const directHeaderWait = 600 * time.Millisecond
const directTimeoutPause = 30 * time.Second

var (
	wikiCSS = regexp.MustCompile(`^/w/load\.php\?lang=ja&modules=[a-zA-Z0-9_.,%-]+&only=styles&skin=minerva$`)
	newsCSS = regexp.MustCompile(`^news\.css\?[a-zA-Z0-9]+$`)
)

func staticTemplate(target, ua string) string {
	switch target {
	case newsOrigin, newsOrigin + "/", newsOrigin + "/news":
		return "news"
	}
	if strings.HasPrefix(target, wikiOrigin+"/wiki/") && strings.Contains(ua, "Mobile") {
		u, err := url.Parse(target)
		if err == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" {
			name := strings.TrimPrefix(u.Path, "/wiki/")
			if name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/:?#\\") {
				return "minerva"
			}
		}
	}
	return ""
}

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(ip)
}

func newStaticClient() *http.Client {
	// DNS 解決後、実際に接続するアドレスを検査する。リダイレクト先は追わない。
	dialer := &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
		addr, err := netip.ParseAddrPort(address)
		if err != nil || !publicAddress(addr.Addr()) {
			return fmt.Errorf("non-public address")
		}
		return nil
	}}
	return &http.Client{
		Transport:     &http.Transport{DialContext: dialer.DialContext, ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type staticFetcher struct {
	client      *http.Client
	mu          sync.Mutex
	retryAfter  map[[32]byte]time.Time
	cssURL, css string
	cssExpires  time.Time
}

func (f *staticFetcher) get(ctx context.Context, target, ua, kind string, limit int64) (string, http.Header, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", nil, 0, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept-Language", acceptLanguage)
	// DNS・接続も含めて主文書の応答開始だけを短く待つ。本文と CSS は全体の期限まで待てる。
	var headerTimer *time.Timer
	if kind == "text/html" {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		headerTimer = time.AfterFunc(directHeaderWait, func() { cancel(context.DeadlineExceeded) })
		req = req.WithContext(ctx)
	}
	resp, err := f.client.Do(req)
	if headerTimer != nil {
		headerTimer.Stop()
	}
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return "", nil, 0, cause
		}
		return "", nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", resp.Header, resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	typ, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || typ != kind || !strings.EqualFold(params["charset"], "utf-8") || resp.Header.Get("Refresh") != "" {
		return "", nil, 0, fmt.Errorf("unexpected %s response", kind)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return "", nil, 0, cause
		}
		return "", nil, 0, err
	}
	if len(data) == 0 || int64(len(data)) > limit || !utf8.Valid(data) {
		return "", nil, 0, fmt.Errorf("invalid %s body", kind)
	}
	return string(data), resp.Header, 200, nil
}

func staticStyles(raw, op string) (paths, inline []string, err error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(raw))
	if err != nil {
		return nil, nil, err
	}
	if !strings.HasSuffix(strings.TrimSpace(raw), "</html>") || !strings.Contains(raw, "</body>") || doc.Find("base,meta[http-equiv],iframe,link[rel=stylesheet][media],style[media]").Length() != 0 {
		return nil, nil, fmt.Errorf("incomplete or unsupported document")
	}
	if op == "minerva" {
		return wikiStyles(doc)
	}
	sheets := doc.Find("link[rel=stylesheet]")
	path, _ := sheets.Attr("href")
	scripts := doc.Find("script")
	src, _ := scripts.Attr("src")
	// 一覧の本文と既知のスクリプトと CSS の組を毎回確かめる。
	if doc.Find("html").AttrOr("op", "") != op ||
		doc.Find("#hnmain .athing.submission .titleline a[href]").Length() == 0 ||
		doc.Find("style,noscript").Length() != 0 ||
		sheets.Length() != 1 || !newsCSS.MatchString(path) || scripts.Length() != 1 ||
		src != "hn.js?"+strings.TrimPrefix(path, "news.css?") {
		return nil, nil, fmt.Errorf("unrecognized news template")
	}
	return []string{newsOrigin + "/" + path}, nil, nil
}

func wikiStyles(doc *goquery.Document) (paths, inline []string, err error) {
	const startup = "/w/load.php?lang=ja&modules=startup&only=scripts&raw=1&skin=minerva"
	scripts := doc.Find("script[src]")
	body := doc.Find("html.client-nojs body.skin-minerva.ns-0.action-view main#content")
	if scripts.Length() != 1 || scripts.AttrOr("src", "") != startup ||
		body.Find("#firstHeading").Length() != 1 ||
		strings.TrimSpace(body.Find(`#mw-content-text .mw-parser-output > section[data-mw-section-id="0"] p`).Text()) == "" ||
		doc.Find("style:not([data-mw-deduplicate]),body link[rel=stylesheet]").Length() != 0 {
		return nil, nil, fmt.Errorf("unrecognized article template")
	}
	for _, script := range doc.Find("script:not([src])").EachIter() {
		js := strings.TrimSpace(script.Text())
		if script.AttrOr("type", "") != "application/ld+json" && !strings.HasPrefix(js, "(function(){var className=") && !strings.HasPrefix(js, "(RLQ=window.RLQ") && !strings.HasPrefix(js, "if(window.mfTempClickHandler)") {
			return nil, nil, fmt.Errorf("unexpected article script")
		}
	}
	sheets := doc.Find("head link[rel=stylesheet]")
	if sheets.Length() == 0 || sheets.Length() > 4 || !strings.Contains(sheets.AttrOr("href", ""), "skins.minerva") {
		return nil, nil, fmt.Errorf("unexpected article stylesheets")
	}
	for _, sheet := range sheets.EachIter() {
		path := sheet.AttrOr("href", "")
		if !wikiCSS.MatchString(path) {
			return nil, nil, fmt.Errorf("unexpected article stylesheet URL")
		}
		paths = append(paths, wikiOrigin+path)
	}
	for _, style := range doc.Find("style").EachIter() {
		inline = append(inline, style.Text())
	}
	return paths, inline, nil
}

func (f *staticFetcher) stylesheet(ctx context.Context, path, ua string, reload bool) (string, error) {
	f.mu.Lock()
	if !reload && f.cssURL == path && time.Now().Before(f.cssExpires) {
		css := f.css
		f.mu.Unlock()
		return css, nil
	}
	f.mu.Unlock()
	css, headers, _, err := f.get(ctx, path, ua, "text/css", 512<<10)
	if err != nil {
		return "", err
	}
	if strings.Contains(strings.ToLower(css), "@import") || !strings.Contains(css, "{") || !strings.Contains(css, "}") {
		return "", fmt.Errorf("unrecognized stylesheet")
	}
	// 記事 HTML は共有しない。公開で有効な版付き CSS だけを1件保持する。
	varyUA := strings.Contains(strings.ToLower(strings.Join(headers.Values("Vary"), ",")), "user-agent")
	if ttl := cacheSeconds(headers); ttl > 0 && strings.HasPrefix(path, newsOrigin+"/") && !varyUA && isPublic(headers) {
		f.mu.Lock()
		f.cssURL, f.css, f.cssExpires = path, css, time.Now().Add(time.Duration(ttl)*time.Second)
		f.mu.Unlock()
	}
	return css, nil
}

func (f *staticFetcher) try(ctx context.Context, target, ua string, program, reload bool) (renderResult, bool) {
	op := staticTemplate(target, ua)
	if op == "" {
		return renderResult{}, false
	}
	key := sha256.Sum256([]byte(target))
	hostKey := sha256.Sum256([]byte("host:" + op))
	f.mu.Lock()
	// 休止中の再読み込みも Chrome で最新の文書を取得する。
	now := time.Now()
	skip := now.Before(f.retryAfter[key]) || now.Before(f.retryAfter[hostKey])
	f.mu.Unlock()
	if skip {
		return renderResult{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	attemptStart := time.Now()
	raw, headers, status, err := f.get(ctx, target, ua, "text/html", 2<<20)
	result := renderResult{route: "direct", responseURL: target, html: raw, status: status, headers: headers}
	// 直接取得だけが拒否されることがある。認証要求や再試行の制限があれば再取得しない。
	retryInChrome := (status == http.StatusForbidden || status == 419) &&
		headers.Get("WWW-Authenticate") == "" && headers.Get("Retry-After") == ""
	if status >= 400 && !retryInChrome {
		return result, true
	}
	var paths, inline []string
	if err == nil {
		paths, inline, err = staticStyles(raw, op)
	}
	result.renderTime = time.Since(attemptStart)
	if err == nil && !program {
		start := time.Now()
		var wg sync.WaitGroup
		texts := make([]stylesheet, len(paths), len(paths)+len(inline))
		errs := make([]error, len(paths))
		for i, path := range paths {
			wg.Go(func() { texts[i].text, errs[i] = f.stylesheet(ctx, path, ua, reload) })
		}
		wg.Wait()
		err = errors.Join(errs...)
		for _, text := range inline {
			texts = append(texts, stylesheet{text: text})
		}
		result.css = texts
		result.cssTime = time.Since(start)
	}
	if err != nil {
		if ctx.Err() == context.Canceled {
			return renderResult{}, false
		}
		attempt := renderResult{route: "direct", renderTime: time.Since(attemptStart)}
		// 応答の遅いホストでは別記事でも二重取得を避ける。形式の不一致は URL ごとに扱う。
		pause := 5 * time.Minute
		if errors.Is(err, context.DeadlineExceeded) {
			key, pause = hostKey, directTimeoutPause
		}
		slog.Warn("direct fetch unavailable", "template", op, "error", err)
		f.mu.Lock()
		// 満杯なら最も古い記録を外し、新たに失敗した記事の二重取得を抑える。
		if _, exists := f.retryAfter[key]; !exists && len(f.retryAfter) >= 256 {
			var oldest [32]byte
			var earliest time.Time
			for k, until := range f.retryAfter {
				if earliest.IsZero() || until.Before(earliest) {
					oldest, earliest = k, until
				}
			}
			delete(f.retryAfter, oldest)
		}
		f.retryAfter[key] = time.Now().Add(pause)
		f.mu.Unlock()
		return attempt, false
	}
	return result, true
}
