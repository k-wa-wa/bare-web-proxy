package proxy

import (
	"cmp"
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/chromedp/cdproto/css"
	"github.com/chromedp/cdproto/network"
	"github.com/evanw/esbuild/pkg/api"
	"github.com/nlnwa/whatwg-url/url"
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

// @import 先には所有要素がない。独立した style として出力すると、親の
// media と @import の条件が外れるため、読み込み元の規則の位置に組み込む。
func inlineImports(ctx context.Context, headers []*css.StyleSheetHeader, sheets []stylesheet, doc documentSnapshot, sources cssSources) ([]stylesheet, error) {
	imported := make(map[string]string)
	aliased := make(map[string]bool)
	var roots []int
	for i, h := range headers {
		if h.OwnerNode == 0 && !h.IsConstructed && h.Origin == css.StyleSheetOriginRegular {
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
			sheet.text, err = sources.bundleCSS(sheet.text, base, lookup)
			if err != nil {
				incomplete = err
			}
		}
		result = append(result, sheet)
	}
	return result, incomplete
}

// esbuild が扱う入力を Chrome が取得済みの CSS に限定する。
// URL の再取得やディスク上のファイル解決は行わない。
func (s cssSources) bundleCSS(text, base string, lookup func(string) (string, bool)) (string, error) {
	var missing atomic.Bool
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
			body, ok := lookup(args.Path)
			if !ok {
				// 未取得の規則だけを空にし、残りの CSS を保ちつつ保存を禁止する。
				missing.Store(true)
			}
			return api.OnLoadResult{Loader: api.LoaderCSS, Contents: &body}, nil
		})
	}}
	out := api.Build(api.BuildOptions{
		Stdin:            &api.StdinOptions{Contents: text, Loader: api.LoaderCSS},
		Bundle:           true,
		Write:            false,
		Plugins:          []api.Plugin{plugin},
		LogLevel:         api.LogLevelSilent,
		Charset:          api.CharsetUTF8,
		MinifyWhitespace: true,
	})
	if len(out.Errors) != 0 || len(out.OutputFiles) != 1 {
		return "", errors.New("CSS bundle failed")
	}
	result := string(out.OutputFiles[0].Contents)
	if missing.Load() {
		return result, errors.New("imported CSS unavailable")
	}
	return result, nil
}
