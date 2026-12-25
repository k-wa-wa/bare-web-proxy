package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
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
	{URLPattern: "https://www.google.com:*/g/collect*", Block: true},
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

type stylesheet struct {
	text, media string
}

type renderResult struct {
	route, responseURL  string
	html                string
	css                 []stylesheet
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
	loader       cdp.LoaderID
	request      network.RequestID
	response     *network.Response
	err          error
	loadDeadline time.Time
	loaded       bool
	domReady     bool
	stoppedEarly bool
}

// 主文書の受信完了後に限り、スクリプトが解析を止めた場合の待機に上限を設ける。
const scriptWait = 5 * time.Second

// 通信後の描画（60Hz で約3フレーム）と後続の fetch・XHR の開始を待つ。
const renderQuietPeriod = 50 * time.Millisecond

func (d documentLoad) ready(requestsSettled bool) bool {
	if d.err != nil {
		return true
	}
	if d.response == nil {
		return false
	}
	if d.response.Status >= 400 || d.stoppedEarly {
		return true
	}
	return (d.loaded && requestsSettled) || (!d.loadDeadline.IsZero() && !time.Now().Before(d.loadDeadline))
}

type stylesheetOwner struct {
	order int
	href  string
	media string
}

type documentSnapshot struct {
	HTML    string `json:"html"`
	URL     string `json:"url"`
	BaseURI string `json:"baseURI"`
	loader  cdp.LoaderID
	owners  map[cdp.BackendNodeID]stylesheetOwner
}

func captureDocument(ctx context.Context, program bool) (documentSnapshot, error) {
	var snapshot documentSnapshot
	err := chromedp.Run(ctx,
		chromedp.WaitVisible("body", chromedp.ByQuery),
		chromedp.Evaluate(`({html: document.documentElement.outerHTML, url: location.href, baseURI: document.baseURI})`, &snapshot),
		chromedp.ActionFunc(func(ctx context.Context) error {
			tree, err := page.GetFrameTree().Do(ctx)
			if err == nil {
				snapshot.loader = tree.Frame.LoaderID
			}
			return err
		}),
	)
	if err != nil || program {
		return snapshot, err
	}
	// 同じ URL の CSS にも異なる条件を指定できるため、元の要素の ID で照合する。
	var nodes []*cdp.Node
	if err := chromedp.Run(ctx, chromedp.Nodes("link[rel~=stylesheet i], style", &nodes, chromedp.ByQueryAll, chromedp.AtLeast(0))); err != nil {
		return snapshot, err
	}
	snapshot.owners = make(map[cdp.BackendNodeID]stylesheetOwner, len(nodes))
	for i, node := range nodes {
		owner := stylesheetOwner{order: i, media: node.AttributeValue("media")}
		if node.LocalName == "link" {
			owner.href = node.AttributeValue("href")
		}
		snapshot.owners[node.BackendNodeID] = owner
	}
	return snapshot, nil
}

func renderPage(ctx context.Context, targetURL, userAgent string, program, reload bool) (renderResult, error) {
	start := time.Now()
	var mu sync.Mutex
	var sheets []*css.StyleSheetHeader
	var importCount int
	var importChars float64
	var importLimitHit bool
	redirects := make(map[string]string)
	responses := make(map[string]network.RequestID)
	var transferred int64
	var noStore bool
	inFlight := make(map[network.RequestID]bool)
	var quietUntil time.Time
	var mainFrame cdp.FrameID
	var current documentLoad
	var pending *documentLoad
	var aborted bool
	// 確定待ちの間も、表示中の文書に対するイベントは元の文書に反映する。
	documentFor := func(id network.RequestID) *documentLoad {
		if pending != nil && pending.request == id {
			return pending
		}
		if current.request == id && id != "" {
			return &current
		}
		return nil
	}
	var cancelCapture context.CancelFunc
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	finishRequest := func(id network.RequestID, exclude bool) {
		if !inFlight[id] {
			return
		}
		delete(inFlight, id)
		if exclude {
			noStore = true
		}
		if len(inFlight) == 0 {
			notify()
		}
	}
	chromedp.ListenTarget(ctx, func(ev any) {
		mu.Lock()
		defer mu.Unlock()
		switch e := ev.(type) {
		case *network.EventLoadingFinished:
			transferred += int64(e.EncodedDataLength)
			// HTML の取得中に完了した通信の結果は、まだ本文に反映されていないことがある。
			if inFlight[e.RequestID] {
				quietUntil = time.Now().Add(renderQuietPeriod)
			}
			finishRequest(e.RequestID, cancelCapture != nil)
			if doc := documentFor(e.RequestID); doc != nil && !doc.domReady {
				doc.loadDeadline = time.Now().Add(scriptWait)
				notify()
			}
		case *css.EventStyleSheetAdded:
			if !program && mainFrame != "" && e.Header.FrameID == mainFrame {
				// 同じ参照が分岐ごとに通知される。展開できない量の CSS は
				// 本文を Chrome から取り寄せる前に除外する。Length は文字数である。
				if importedSheet(e.Header) {
					if importCount >= maxCSSBundles*maxImportRules || importChars+e.Header.Length > maxCSSInput {
						importLimitHit = true
						noStore = true
						return
					}
					importCount++
					importChars += e.Header.Length
				}
				sheets = append(sheets, e.Header)
			}
		case *css.EventStyleSheetRemoved:
			sheets = slices.DeleteFunc(sheets, func(h *css.StyleSheetHeader) bool { return h.StyleSheetID == e.StyleSheetID })
		case *network.EventRequestWillBeSent:
			if !program && e.FrameID == mainFrame && e.Type == network.ResourceTypeStylesheet && e.RedirectResponse != nil {
				redirects[e.RedirectResponse.URL] = e.Request.URL
			}
			if e.Type == network.ResourceTypeFetch || e.Type == network.ResourceTypeXHR {
				inFlight[e.RequestID] = true
			}
			if e.Type != network.ResourceTypeDocument {
				return
			}
			if mainFrame == "" {
				mainFrame = e.FrameID
			}
			if e.FrameID != mainFrame {
				return
			}
			if pending == nil || pending.request != e.RequestID || pending.loader != e.LoaderID {
				if current.request != "" {
					noStore = true
					if cancelCapture != nil {
						cancelCapture()
					}
				}
				pending = &documentLoad{loader: e.LoaderID, request: e.RequestID}
				aborted = false
				notify()
			}
			if e.RedirectResponse != nil && !samePage(targetURL, e.Request.URL) {
				noStore = true
			}
		case *network.EventResponseReceived:
			if !program && e.FrameID == mainFrame && e.Type == network.ResourceTypeStylesheet && e.Response != nil {
				responses[e.Response.URL] = e.RequestID
			}
			doc := documentFor(e.RequestID)
			if e.Type == network.ResourceTypeDocument && doc != nil && e.LoaderID == doc.loader {
				doc.response = e.Response
				if doc.response == nil || doc.response.Status == 0 {
					doc.err = fmt.Errorf("missing document response")
				}
				notify()
			}
		case *network.EventLoadingFailed:
			// プロキシ自身が遮断した画像・計測通信は読み込み失敗に含めない。
			finishRequest(e.RequestID, e.BlockedReason != network.BlockedReasonInspector)
			if doc := documentFor(e.RequestID); doc != nil {
				if doc == pending && current.request != "" && e.Canceled && e.ErrorText == "net::ERR_ABORTED" {
					// 直後に別の遷移が始まることがあるため、ここでは本文を確定しない。
					aborted = true
				} else {
					doc.err = fmt.Errorf("document load failed: %s", e.ErrorText)
					if cancelCapture != nil {
						cancelCapture()
					}
				}
				notify()
			}
		case *page.EventFrameNavigated:
			if e.Frame.ID == mainFrame && pending != nil && e.Frame.LoaderID == pending.loader {
				current = *pending
				pending = nil
				notify()
			}
		case *page.EventFrameStoppedLoading:
			if e.FrameID != mainFrame {
				return
			}
			if pending != nil && aborted {
				pending = nil
			}
			// window.stop() やアプリ起動では DOMContentLoaded が来ないことがある。
			if pending == nil && (!current.domReady || aborted) {
				current.stoppedEarly = true
				notify()
			}
		case *page.EventLifecycleEvent:
			if current.loader == "" || e.LoaderID != current.loader || e.FrameID != mainFrame {
				return
			}
			switch e.Name {
			case "DOMContentLoaded":
				current.domReady = true
				current.loadDeadline = time.Now().Add(2 * time.Second)
				notify()
			case "load":
				current.loaded = true
				// 通信と描画を合わせて最長300ミリ秒待つ。解析後の2秒の上限は延ばさない。
				if deadline := time.Now().Add(300 * time.Millisecond); deadline.Before(current.loadDeadline) {
					current.loadDeadline = deadline
				}
				notify()
			}
		case *network.EventResponseReceivedExtraInfo:
			for k := range e.Headers {
				if strings.EqualFold(k, "Set-Cookie") {
					noStore = true
				}
			}
		case *network.EventRequestWillBeSentExtraInfo:
			for k := range e.Headers {
				if strings.EqualFold(k, "Cookie") || strings.EqualFold(k, "Authorization") {
					noStore = true
				}
			}
		}
	})
	var result renderResult
	err := chromedp.Run(ctx,
		network.SetBlockedURLs().WithURLPatterns(blockedURLPatterns),
		network.SetCacheDisabled(reload),
		// バックグラウンドのタブでも requestAnimationFrame による更新を進める。
		emulation.SetFocusEmulationEnabled(true),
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
	var snapshot []*css.StyleSheetHeader
	var document documentSnapshot
	var sources cssSources
	for {
		mu.Lock()
		doc := current
		if pending != nil {
			doc = *pending
		}
		settled := len(inFlight) == 0 && !time.Now().Before(quietUntil)
		if !doc.ready(settled) {
			wake := doc.loadDeadline
			if doc.loaded && len(inFlight) == 0 && quietUntil.Before(wake) {
				wake = quietUntil
			}
			mu.Unlock()
			var deadline <-chan time.Time
			if !wake.IsZero() && doc.response != nil {
				deadline = time.After(time.Until(wake))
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

		complete := doc.domReady && doc.loaded && !doc.stoppedEarly && settled
		captureCtx, cancel := context.WithCancel(ctx)
		cancelCapture = cancel
		mu.Unlock()

		pageData, err := captureDocument(captureCtx, program)
		mu.Lock()
		interrupted := captureCtx.Err() != nil && ctx.Err() == nil
		cancel()
		cancelCapture = nil
		if interrupted || pending != nil || current.request != doc.request || current.loader != doc.loader {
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
		if doc.stoppedEarly && pageData.loader != doc.loader {
			mu.Unlock()
			return result, fmt.Errorf("document changed after navigation was aborted")
		}
		result.html = pageData.HTML
		if importLimitHit {
			slog.Warn("stylesheet import capture limit exceeded", "accepted", importCount)
		}
		snapshot = slices.Clone(sheets)
		document = pageData
		sources = cssSources{redirects: maps.Clone(redirects), responses: maps.Clone(responses)}
		result.bytes = transferred
		if complete && len(inFlight) == 0 && !noStore && !doc.response.FromServiceWorker &&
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
	cssCtx := cdp.WithExecutor(ctx, chromedp.FromContext(ctx).Target)
	result.css, err = fetchStylesheets(cssCtx, snapshot, document.owners)
	var importErr error
	if len(snapshot) > 0 {
		result.css, importErr = inlineImports(cssCtx, snapshot, result.css, document, sources)
		if importErr != nil {
			slog.Warn("stylesheet import incomplete", "error", importErr)
		}
	}
	result.cssTime = time.Since(start)
	if err != nil || importErr != nil {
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

// 同時実行数を制限し、完了順にかかわらず入力のヘッダーと同じ順で返す。
func fetchStylesheets(ctx context.Context, sheets []*css.StyleSheetHeader, owners map[cdp.BackendNodeID]stylesheetOwner) ([]stylesheet, error) {
	texts := make([]stylesheet, len(sheets))
	if len(sheets) == 0 {
		return texts, nil
	}
	var wg sync.WaitGroup
	jobs := make(chan int)
	errs := make([]error, len(sheets))

	for range min(4, len(sheets)) {
		wg.Go(func() {
			for i := range jobs {
				texts[i].text, errs[i] = css.GetStyleSheetText(sheets[i].StyleSheetID).Do(ctx)
				texts[i].media = owners[sheets[i].OwnerNode].media
			}
		})
	}
	for i := range sheets {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			slog.Warn("stylesheet retrieval incomplete", "id", sheets[i].StyleSheetID, "error", err)
			return texts, err
		}
	}
	return texts, nil
}
