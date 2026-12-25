package proxy

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/css"
	"github.com/chromedp/cdproto/network"
	"github.com/evanw/esbuild/pkg/api"
	"github.com/nlnwa/whatwg-url/url"
	"github.com/tdewolff/parse/v2"
	csslex "github.com/tdewolff/parse/v2/css"
)

var importRule = regexp.MustCompile(`(?i)@import\b`)

type cssSources struct {
	redirects map[string]string
	responses map[string]network.RequestID
}

func (s cssSources) resolve(base, ref string) (string, error) {
	// 空白、ホスト名、クエリの符号化などをブラウザの URL 規則に合わせる。
	target, err := url.ParseRef(base, ref)
	if err != nil {
		return "", err
	}
	// CSS の SourceURL と異なり、通信・転送の URL にはフラグメントがない。
	key := target.Href(true)
	for range len(s.redirects) {
		next, ok := s.redirects[key]
		if !ok {
			break
		}
		key = next
	}
	return key, nil
}

func importedSheet(h *css.StyleSheetHeader) bool {
	return h.OwnerNode == 0 && !h.IsConstructed && h.Origin == css.StyleSheetOriginRegular
}

// @import 先には所有要素がない。独立した style として出力すると、親の
// media と @import の条件が外れるため、読み込み元の規則の位置に組み込む。
func inlineImports(ctx context.Context, headers []*css.StyleSheetHeader, sheets []stylesheet, doc documentSnapshot, sources cssSources) ([]stylesheet, error) {
	imported := make(map[string]string)
	aliased := make(map[string]bool)
	var roots []int
	for i, h := range headers {
		if importedSheet(h) {
			if h.HasSourceURL {
				aliased[sheets[i].text] = true
			} else {
				key, _, _ := strings.Cut(h.SourceURL, "#")
				imported[key] = sheets[i].text
			}
		} else {
			roots = append(roots, i)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var budget cssBudget
	// sourceURL コメントは開発者ツール用の別名であり、実際の URL とは限らない。
	// 同じ主フレームで受信済みの応答と本文が一致するときだけ対応付ける。
	lookup := func(key string) (string, bool) {
		text, ok := imported[key]
		if ok || len(aliased) == 0 {
			return text, ok
		}
		id, ok := sources.responses[key]
		if !ok {
			return "", false
		}
		body, err := network.GetResponseBody(id).Do(ctx)
		if err != nil || !aliased[string(body)] {
			return "", false
		}
		return string(body), true
	}

	// CSS イベントの到着順は一定でない。所有要素の文書順を優先する。
	order := func(i int) int {
		if owner, ok := doc.owners[headers[i].OwnerNode]; ok {
			return owner.order
		}
		return len(doc.owners)
	}
	slices.SortStableFunc(roots, func(i, j int) int { return cmp.Compare(order(i), order(j)) })

	var incomplete error
	result := make([]stylesheet, 0, len(roots))
	for _, i := range roots {
		sheet := sheets[i]
		if importRule.MatchString(sheet.text) {
			h := headers[i]
			base := h.SourceURL
			// スクリプトが作成した style では IsInline が false になる。
			owner := doc.owners[h.OwnerNode]
			if h.IsInline || base == "" || h.HasSourceURL {
				base = doc.BaseURI
				if owner.href != "" {
					var err error
					base, err = sources.resolve(base, owner.href)
					if err != nil {
						incomplete = errors.New("invalid stylesheet base URL")
					}
				}
			}
			var err error
			sheet.text, err = budget.bundle(ctx, sources, sheet.text, base, lookup)
			if err != nil {
				incomplete = err
			}
		}
		result = append(result, sheet)
	}
	return result, incomplete
}

// 128 MiB のコンテナで複数ページの展開が重ならないようにする。
// 入出力の上限と待ち時間は同じページ内の全バンドルで共有する。
const (
	maxCSSInput    = 128 << 10
	maxCSSOutput   = 256 << 10
	maxCSSNesting  = 64
	maxImportRules = 8
	maxCSSBundles  = 32
)

var cssBuildSlot = make(chan struct{}, 1)
var errCSSLimit = errors.New("stylesheet expansion limit exceeded")

type cssBudget struct {
	input, output, builds int
}

// 同じ URL の異なる条件での反復も展開量を増やす。URL の種類数ではなく、
// 親とその読み込み先にある規則の総数を数え、連鎖と分岐をともに制限する。
func (b *cssBudget) check(text string, rules *int) error {
	if len(text) > maxCSSInput-b.input {
		return errCSSLimit
	}
	b.input += len(text)
	lexer := csslex.NewLexer(parse.NewInputString(text))
	depth := 0
	for {
		kind, token := lexer.Next()
		switch kind {
		case csslex.ErrorToken:
			if lexer.Err() == io.EOF {
				return nil
			}
			return lexer.Err()
		case csslex.FunctionToken, csslex.LeftParenthesisToken, csslex.LeftBraceToken, csslex.LeftBracketToken:
			depth++
			if depth > maxCSSNesting {
				return errCSSLimit
			}
		case csslex.RightParenthesisToken, csslex.RightBraceToken, csslex.RightBracketToken:
			depth = max(0, depth-1)
		case csslex.AtKeywordToken:
			if bytes.EqualFold(token, []byte("@import")) || bytes.ContainsRune(token, '\\') {
				*rules++
				if *rules > maxImportRules {
					return errCSSLimit
				}
			}
		}
	}
}

func (b *cssBudget) bundle(ctx context.Context, sources cssSources, text, base string, lookup func(string) (string, bool)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if b.builds >= maxCSSBundles {
		return "", errCSSLimit
	}
	b.builds++
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case cssBuildSlot <- struct{}{}:
	}
	// esbuild の停止処理が続いていても呼び出し元の期限は守る。停止完了までは枠を返さない。
	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-cssBuildSlot }()
		body, err := b.build(ctx, sources, text, base, lookup)
		done <- result{body, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case out := <-done:
		return out.text, out.err
	}
}

// esbuild が扱う入力を Chrome が取得済みの CSS に限定する。
// URL の再取得やディスク上のファイル解決は行わない。
func (b *cssBudget) build(ctx context.Context, s cssSources, text, base string, lookup func(string) (string, bool)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var rules int
	if err := b.check(text, &rules); err != nil {
		return "", err
	}
	var mu sync.Mutex
	var incomplete error
	plugin := api.Plugin{Name: "captured-css", Setup: func(build api.PluginBuild) {
		build.OnResolve(api.OnResolveOptions{Filter: ".*"}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			// 画像やフォントの URL は解決せず、既存の CSP を適用する。
			if args.Kind != api.ResolveCSSImportRule {
				return api.OnResolveResult{External: true}, nil
			}
			parent := base
			if args.Namespace == "captured" {
				parent = args.Importer
			}
			key, err := s.resolve(parent, args.Path)
			if err != nil {
				// 絶対 URL にならない参照も未取得として扱い、他の規則を残す。
				key = "invalid"
			}
			return api.OnResolveResult{Path: key, Namespace: "captured"}, nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: "captured"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			// OnLoad は複数の読み込み先に対して並列に呼ばれる。
			mu.Lock()
			defer mu.Unlock()
			if err := ctx.Err(); err != nil {
				return api.OnLoadResult{}, err
			}
			body, ok := lookup(args.Path)
			if !ok {
				incomplete = errors.New("imported CSS unavailable")
			} else if err := b.check(body, &rules); err != nil {
				// 上限を超えた参照だけを空にし、親の規則を保ちつつ保存を禁止する。
				incomplete = err
				body = ""
			}
			return api.OnLoadResult{Loader: api.LoaderCSS, Contents: &body}, nil
		})
	}}
	build, setupErr := api.Context(api.BuildOptions{
		Stdin:            &api.StdinOptions{Contents: text, Loader: api.LoaderCSS},
		Bundle:           true,
		Write:            false,
		Plugins:          []api.Plugin{plugin},
		LogLevel:         api.LogLevelSilent,
		Charset:          api.CharsetUTF8,
		MinifyWhitespace: true,
	})
	if setupErr != nil {
		return "", errors.New("CSS bundle setup failed")
	}
	defer build.Dispose()
	stop := context.AfterFunc(ctx, build.Cancel)
	defer stop()
	out := build.Rebuild()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(out.Errors) != 0 || len(out.OutputFiles) != 1 {
		return "", errors.New("CSS bundle failed")
	}
	content := out.OutputFiles[0].Contents
	if len(content) > maxCSSOutput-b.output {
		return "", errCSSLimit
	}
	b.output += len(content)
	return string(content), incomplete
}
