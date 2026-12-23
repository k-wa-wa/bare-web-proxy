package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/css"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

var blockedURLPatterns = []*network.BlockPattern{
	// 画像
	{URLPattern: "*://*:*/*.png", Block: true},
	{URLPattern: "*://*:*/*.jpg", Block: true},
	{URLPattern: "*://*:*/*.jpeg", Block: true},
	{URLPattern: "*://*:*/*.gif", Block: true},
	{URLPattern: "*://*:*/*.webp", Block: true},
	{URLPattern: "*://*:*/*.svg", Block: true},
	{URLPattern: "*://*:*/*.ico", Block: true},
	// 動画・音声
	{URLPattern: "*://*:*/*.mp4", Block: true},
	{URLPattern: "*://*:*/*.webm", Block: true},
	{URLPattern: "*://*:*/*.m3u8", Block: true},
	{URLPattern: "*://*:*/*.mp3", Block: true},
	{URLPattern: "*://*:*/*.ogg", Block: true},
	{URLPattern: "*://*:*/*.wav", Block: true},
	{URLPattern: "*://*:*/*.ts", Block: true},
	// フォント
	{URLPattern: "*://*:*/*.woff", Block: true},
	{URLPattern: "*://*:*/*.woff2", Block: true},
	{URLPattern: "*://*:*/*.ttf", Block: true},
	{URLPattern: "*://*:*/*.otf", Block: true},
	// 広告・アナリティクス・トラッカー
	{URLPattern: "*://*.google-analytics.com/*", Block: true},
	{URLPattern: "*://*.googlesyndication.com/*", Block: true},
	{URLPattern: "*://*.doubleclick.net/*", Block: true},
	{URLPattern: "*://*analytics*/*", Block: true},
	{URLPattern: "*://*adservice*/*", Block: true},
	{URLPattern: "*://*adsystem*/*", Block: true},
	{URLPattern: "*://*adnxs*/*", Block: true},
	{URLPattern: "*://*.scorecardresearch.com/*", Block: true},
	{URLPattern: "*://*.criteo.com/*", Block: true},
	{URLPattern: "*://*.hotjar.com/*", Block: true},
	{URLPattern: "*://*.outbrain.com/*", Block: true},
	{URLPattern: "*://*.taboola.com/*", Block: true},
}

const acceptLanguage = "ja-JP,ja;q=0.9,en-US;q=0.8,en;q=0.7"

type renderResult struct {
	route, responseURL  string
	html                string
	css                 []string
	bytes               int64
	status              int
	headers             http.Header
	renderTime, cssTime time.Duration
}

func responseHeaders(headers network.Headers) http.Header {
	h := make(http.Header)
	for name, value := range headers {
		for _, v := range strings.Split(fmt.Sprint(value), "\n") {
			h.Add(name, v)
		}
	}
	return h
}

// 主フレームの文書ごとに応答と読み込み状態をまとめる。
type documentLoad struct {
	frame        cdp.FrameID
	loader       cdp.LoaderID
	request      network.RequestID
	response     *network.Response
	err          error
	loadDeadline time.Time
	loaded       bool
}

// DOMContentLoaded は必須とし、非同期リソースの完了はその後最大2秒待つ。
func (d documentLoad) ready() bool {
	if d.err != nil {
		return true
	}
	if d.response == nil {
		return false
	}
	if d.response.Status >= 400 {
		return true
	}
	return !d.loadDeadline.IsZero() && (d.loaded || !time.Now().Before(d.loadDeadline))
}

type documentSnapshot struct {
	HTML   string `json:"html"`
	URL    string `json:"url"`
	loader cdp.LoaderID
}

func captureDocument(ctx context.Context) (documentSnapshot, error) {
	var snapshot documentSnapshot
	err := chromedp.Run(ctx,
		chromedp.WaitVisible("body", chromedp.ByQuery),
		chromedp.Evaluate(`({html: document.documentElement.outerHTML, url: location.href})`, &snapshot),
		chromedp.ActionFunc(func(ctx context.Context) error {
			tree, err := page.GetFrameTree().Do(ctx)
			if err == nil {
				snapshot.loader = tree.Frame.LoaderID
			}
			return err
		}),
	)
	return snapshot, err
}

func renderPage(ctx context.Context, targetURL, userAgent string, program, reload bool) (renderResult, error) {
	start := time.Now()
	var mu sync.Mutex
	var ids []cdp.StyleSheetID
	var transferred int64
	var sensitive bool
	var current documentLoad
	var cancelCapture context.CancelFunc
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	chromedp.ListenTarget(ctx, func(ev any) {
		mu.Lock()
		defer mu.Unlock()
		switch e := ev.(type) {
		case *network.EventLoadingFinished:
			transferred += int64(e.EncodedDataLength)
		case *css.EventStyleSheetAdded:
			if !program {
				ids = append(ids, e.Header.StyleSheetID)
			}
		case *css.EventStyleSheetRemoved:
			ids = slices.DeleteFunc(ids, func(id cdp.StyleSheetID) bool { return id == e.StyleSheetID })
		case *network.EventRequestWillBeSent:
			if e.Type != network.ResourceTypeDocument || current.frame != "" && current.frame != e.FrameID {
				return
			}
			if e.RequestID != current.request || e.LoaderID != current.loader {
				if current.request != "" {
					// JS で遷移した場合、元の URL には別文書の結果を保存しない。
					sensitive = true
					if cancelCapture != nil {
						cancelCapture()
					}
				}
				current = documentLoad{frame: e.FrameID, loader: e.LoaderID, request: e.RequestID}
				notify()
			}
			if e.RedirectResponse != nil && !samePage(targetURL, e.Request.URL) {
				sensitive = true
			}
		case *network.EventResponseReceived:
			if e.Type == network.ResourceTypeDocument && e.RequestID == current.request && e.LoaderID == current.loader {
				current.response = e.Response
				if current.response == nil || current.response.Status == 0 {
					current.err = fmt.Errorf("missing document response")
				}
				notify()
			}
		case *network.EventLoadingFailed:
			if e.RequestID == current.request {
				current.err = fmt.Errorf("document load failed: %s", e.ErrorText)
				notify()
			}
		case *page.EventLifecycleEvent:
			if current.loader == "" || e.LoaderID != current.loader || e.FrameID != current.frame {
				return
			}
			switch e.Name {
			case "DOMContentLoaded":
				current.loadDeadline = time.Now().Add(2 * time.Second)
				notify()
			case "load":
				current.loaded = true
				notify()
			}
		case *network.EventResponseReceivedExtraInfo:
			for k := range e.Headers {
				if strings.EqualFold(k, "Set-Cookie") {
					sensitive = true
				}
			}
		case *network.EventRequestWillBeSentExtraInfo:
			for k := range e.Headers {
				if strings.EqualFold(k, "Cookie") || strings.EqualFold(k, "Authorization") {
					sensitive = true
				}
			}
		}
	})
	var result renderResult
	err := chromedp.Run(ctx,
		network.SetBlockedURLs().WithURLPatterns(blockedURLPatterns),
		network.SetCacheDisabled(reload),
		emulation.SetUserAgentOverride(userAgent).WithAcceptLanguage(acceptLanguage).WithPlatform("Windows"),
		hideWebDriver(),
		chromedp.ActionFunc(func(ctx context.Context) error {
			_, _, msg, _, err := page.Navigate(targetURL).Do(ctx)
			if err != nil {
				return err
			}
			if msg != "" {
				return fmt.Errorf("navigation failed: %s", msg)
			}
			return nil
		}),
	)
	if err != nil {
		return result, err
	}
	var snapshot []cdp.StyleSheetID
	for {
		mu.Lock()
		doc := current
		if !doc.ready() {
			mu.Unlock()
			var deadline <-chan time.Time
			if !doc.loadDeadline.IsZero() && doc.response != nil {
				deadline = time.After(time.Until(doc.loadDeadline))
			}
			select {
			case <-ctx.Done():
				return result, ctx.Err()
			case <-changed:
			case <-deadline:
			}
			continue
		}
		if doc.err != nil {
			mu.Unlock()
			return result, doc.err
		}
		result.status = int(doc.response.Status)
		if result.status >= 400 {
			mu.Unlock()
			return result, nil
		}

		captureCtx, cancel := context.WithCancel(ctx)
		cancelCapture = cancel
		mu.Unlock()

		pageData, err := captureDocument(captureCtx)
		cancel()
		mu.Lock()
		cancelCapture = nil
		if current.request != doc.request || current.loader != doc.loader {
			// 本文の取得中に遷移したので、新しい主文書を待つ。
			mu.Unlock()
			continue
		}
		if current.err != nil {
			err = current.err
		}
		if err != nil {
			mu.Unlock()
			return result, err
		}
		result.html = pageData.HTML
		snapshot = slices.Clone(ids)
		result.bytes = transferred
		if doc.loaded && !sensitive && !doc.response.FromServiceWorker &&
			pageData.loader == doc.loader && pageData.URL == doc.response.URL && samePage(targetURL, doc.response.URL) {
			result.responseURL = doc.response.URL
			result.headers = responseHeaders(doc.response.Headers)
		}
		mu.Unlock()
		break
	}
	result.route = "chrome"
	result.renderTime = time.Since(start)
	start = time.Now()
	result.css, err = fetchStylesheets(cdp.WithExecutor(ctx, chromedp.FromContext(ctx).Target), snapshot)
	result.cssTime = time.Since(start)
	if err != nil {
		result.headers = nil
	}
	return result, ctx.Err()
}

// hideWebDriver injects JS to conceal automation markers from bot detection.
func hideWebDriver() chromedp.Action {
	return chromedp.ActionFunc(func(ctx context.Context) error {
		_, err := page.AddScriptToEvaluateOnNewDocument(`
			Object.defineProperty(navigator, 'webdriver', { get: () => undefined });
			window.chrome = { runtime: {}, loadTimes: function() {}, csi: function() {}, app: {} };
			Object.defineProperty(navigator, 'plugins', {
				get: () => [{ description: "Portable Document Format", filename: "internal-pdf-viewer", name: "Chrome PDF Viewer" }]
			});
		`).Do(ctx)
		return err
	})
}

// 同時実行数を制限し、完了順にかかわらず CSS の適用順を維持する。
func fetchStylesheets(ctx context.Context, ids []cdp.StyleSheetID) ([]string, error) {
	texts := make([]string, len(ids))
	if len(ids) == 0 {
		return texts, nil
	}
	var wg sync.WaitGroup
	jobs := make(chan int)
	errs := make([]error, len(ids))

	for range min(4, len(ids)) {
		wg.Go(func() {
			for i := range jobs {
				texts[i], errs[i] = css.GetStyleSheetText(ids[i]).Do(ctx)
			}
		})
	}
	for i := range ids {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			slog.Warn("stylesheet retrieval incomplete", "id", ids[i], "error", err)
			return texts, err
		}
	}
	return texts, nil
}
