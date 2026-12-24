package proxy

import (
	"errors"
	"net/url"
	"regexp"
	"sync/atomic"

	"github.com/chromedp/cdproto/css"
	"github.com/evanw/esbuild/pkg/api"
)

var importRule = regexp.MustCompile(`(?i)@import\b`)

// @import 先には所有要素がない。独立した style として出力すると、親の
// media と @import の条件が外れるため、読み込み元の規則の位置に組み込む。
func inlineImports(headers []*css.StyleSheetHeader, sheets []stylesheet, baseURI string, redirects map[string]string) ([]stylesheet, error) {
	imported := make(map[string]string)
	var roots []int
	for i, h := range headers {
		if h.OwnerNode == 0 && !h.IsConstructed && h.Origin == css.StyleSheetOriginRegular {
			imported[h.SourceURL] = sheets[i].text
		} else {
			roots = append(roots, i)
		}
	}
	var incomplete error
	result := make([]stylesheet, 0, len(roots))
	for _, i := range roots {
		sheet := sheets[i]
		if importRule.MatchString(sheet.text) {
			base := headers[i].SourceURL
			if headers[i].IsInline {
				base = baseURI
			}
			var err error
			sheet.text, err = bundleCSS(sheet.text, base, imported, redirects)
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
func bundleCSS(text, base string, imported, redirects map[string]string) (string, error) {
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
			u, err := url.Parse(parent)
			if err != nil {
				return api.OnResolveResult{}, err
			}
			target, err := u.Parse(args.Path)
			if err != nil {
				return api.OnResolveResult{}, err
			}
			key := target.String()
			// Chrome が報告する CSS の URL は転送後のものとなる。
			for range len(redirects) {
				next, ok := redirects[key]
				if !ok {
					break
				}
				key = next
			}
			if key == "" {
				return api.OnResolveResult{}, errors.New("empty stylesheet URL")
			}
			return api.OnResolveResult{Path: key, Namespace: "captured"}, nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: "captured"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			body, ok := imported[args.Path]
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
