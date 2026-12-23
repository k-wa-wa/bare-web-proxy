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

func renderPage(ctx context.Context, targetURL, userAgent string, program, reload bool) (renderResult, error) {
	start := time.Now()
	var mu sync.Mutex
	var ids []cdp.StyleSheetID
	var transferred int64
	var sensitive bool
	// 最初の主文書と同じローダーのイベントだけを待つ。iframe の完了は判定に使わない。
	var loader cdp.LoaderID
	var requestID network.RequestID
	response := make(chan *network.Response, 1)
	domReady, loaded := make(chan struct{}), make(chan struct{})
	markDOMReady := sync.OnceFunc(func() { close(domReady) })
	markLoaded := sync.OnceFunc(func() { close(loaded) })
	failed := make(chan error, 1)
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
			if e.Type == network.ResourceTypeDocument && requestID == "" {
				loader, requestID = e.LoaderID, e.RequestID
			}
			if e.RequestID == requestID && e.RedirectResponse != nil && !samePage(targetURL, e.Request.URL) {
				sensitive = true
			}
		case *network.EventResponseReceived:
			if e.Type == network.ResourceTypeDocument && e.RequestID == requestID {
				response <- e.Response
			}
		case *network.EventLoadingFailed:
			if e.RequestID == requestID {
				failed <- fmt.Errorf("document load failed: %s", e.ErrorText)
			}
		case *page.EventLifecycleEvent:
			if loader != "" && e.LoaderID == loader {
				switch e.Name {
				case "DOMContentLoaded":
					markDOMReady()
				case "load":
					markLoaded()
				}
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
	var document *network.Response
	select {
	case <-ctx.Done():
		return result, ctx.Err()
	case err := <-failed:
		return result, err
	case document = <-response:
	}
	if document == nil || document.Status == 0 {
		return result, fmt.Errorf("missing document response")
	}
	result.status = int(document.Status)
	if result.status >= 400 {
		return result, nil
	}
	// DOMContentLoaded までは defer も含めて必ず待つ。遅い非同期リソースは本文を妨げない。
	select {
	case <-ctx.Done():
		return result, ctx.Err()
	case err := <-failed:
		return result, err
	case <-domReady:
	}
	complete := false
	select {
	case <-ctx.Done():
		return result, ctx.Err()
	case err := <-failed:
		return result, err
	case <-loaded:
		complete = true
	case <-time.After(2 * time.Second):
	}
	err = chromedp.Run(ctx, chromedp.WaitVisible("body", chromedp.ByQuery), chromedp.Evaluate("document.documentElement.outerHTML", &result.html))
	if err != nil {
		return result, err
	}
	mu.Lock()
	snapshot := slices.Clone(ids)
	result.bytes = transferred
	if complete && !sensitive && samePage(targetURL, document.URL) && !document.FromServiceWorker {
		result.responseURL = document.URL
		result.headers = responseHeaders(document.Headers)
	}
	mu.Unlock()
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
