package proxy

import (
	"fmt"
	stdhtml "html"
	"net/url"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"

	"bare-web-proxy/internal/proxy/modifiers"
)

const proxyBaseURL = "/proxy"

var styleCloseRegex = regexp.MustCompile(`(?i)</style\b`)

// processHTML strips unwanted tags, injects CSS, rewrites links, and embeds the toolbar.
// programMode is intended for AI agent callers (LLM-driven content fetching, summarization,
// information extraction, etc.) that consume the response as text rather than render it. When
// programMode is true, link rewriting and the toolbar container/script embeds are skipped so
// callers receive content-relevant markup with hrefs left as absolute URLs instead of being
// rewritten to /proxy?url=... relay links. The original-page CSS re-embed, the reader.css
// stylesheet link, and domain-specific display patches (modifiers.ModifyDocument) are also
// skipped, since they exist purely to make the page look right in a browser and only add
// tokens an agent has no use for. Program mode also removes non-content layout elements
// (nav/header/footer/aside), class/style/data-* attributes, and HTML comments, since they
// carry presentational/structural/metadata weight that isn't useful to an agent reading the
// response as text.
func (h *Handler) processHTML(rawHTML string, targetURL string, sheets []stylesheet, programMode bool) (string, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rawHTML))
	if err != nil {
		return "", err
	}

	if !programMode && strings.HasPrefix(targetURL, wikiOrigin+"/wiki/") {
		// スクリプト除去後にも折り畳まれた本文を読めるようにする。
		doc.Find("html.client-js:has(body.skin-minerva)").RemoveClass("client-js").AddClass("client-nojs")
	}
	stripTags(doc, programMode)
	if programMode {
		stripStructuralTags(doc)
		stripPresentationalAttrs(doc)
		removeComments(doc)
	} else {
		h.injectCSS(doc, sheets)
		rewriteLinks(doc, targetURL)
		h.injectToolbar(doc, targetURL)
		modifiers.ModifyDocument(doc, targetURL)
	}

	return doc.Html()
}

func stripTags(doc *goquery.Document, programMode bool) {
	doc.Find("script, noscript, iframe, img, svg, video, style, link[rel=stylesheet]").Remove()
	if !programMode {
		doc.Find("object").RemoveAttr("data")
		doc.Find("audio, source, track, embed, link, meta[http-equiv]").Remove()
	}
}

// stripStructuralTags removes non-content layout elements (navigation menus,
// site headers/footers, sidebars) that add noise/tokens for programmatic
// callers but carry no article content of their own.
func stripStructuralTags(doc *goquery.Document) {
	doc.Find("nav, header, footer, aside").Remove()
}

// stripPresentationalAttrs removes class, style, and data-* attributes from every
// remaining element. These carry styling/frontend metadata that isn't needed to
// understand a page's content, but link resolution and accessibility attributes
// (id, href, src, alt, ...) are left untouched.
func stripPresentationalAttrs(doc *goquery.Document) {
	doc.Find("*").Each(func(_ int, s *goquery.Selection) {
		if len(s.Nodes) == 0 {
			return
		}
		var toRemove []string
		for _, attr := range s.Nodes[0].Attr {
			if attr.Key == "class" || attr.Key == "style" || strings.HasPrefix(attr.Key, "data-") {
				toRemove = append(toRemove, attr.Key)
			}
		}
		for _, name := range toRemove {
			s.RemoveAttr(name)
		}
	})
}

// removeComments deletes every HTML comment node from the document.
func removeComments(doc *goquery.Document) {
	if len(doc.Nodes) == 0 {
		return
	}
	var comments []*html.Node
	for n := range doc.Nodes[0].Descendants() {
		if n.Type == html.CommentNode {
			comments = append(comments, n)
		}
	}
	for _, n := range comments {
		if n.Parent != nil {
			n.Parent.RemoveChild(n)
		}
	}
}

func (h *Handler) injectCSS(doc *goquery.Document, sheets []stylesheet) {
	head := doc.Find("head")
	for _, sheet := range sheets {
		if sheet.text == "" {
			continue
		}
		// XSS対策: CSS内の </style> をエスケープ
		safe := styleCloseRegex.ReplaceAllString(sheet.text, `/* style closed */`)
		media := ""
		if sheet.media != "" {
			media = ` media="` + stdhtml.EscapeString(sheet.media) + `"`
		}
		head.AppendHtml(`<style data-proxy-style="original"` + media + `>` + "\n" + safe + "\n</style>")
	}
	head.AppendHtml(`<link rel="stylesheet" id="proxy-reader-style" href="` + h.assetURL("reader.css") + `" media="print">`)
}

func rewriteLinks(doc *goquery.Document, targetURL string) {
	base, _ := url.Parse(targetURL)
	if href, ok := doc.Find("base[href]").First().Attr("href"); ok && base != nil {
		if u, err := base.Parse(strings.TrimSpace(href)); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			base = u
		}
	}
	doc.Find("base").Remove()

	doc.Find("a").Each(func(_ int, s *goquery.Selection) {
		href, exists := s.Attr("href")
		if !exists {
			return
		}
		absolute := resolveHref(href, base)
		if absolute == "" {
			return
		}
		s.SetAttr("href", fmt.Sprintf("%s?url=%s", proxyBaseURL, url.QueryEscape(absolute)))
	})
}

func resolveHref(href string, base *url.URL) string {
	switch {
	case strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://"):
		return href
	case strings.HasPrefix(href, "//"):
		scheme := "https"
		if base != nil && base.Scheme != "" {
			scheme = base.Scheme
		}
		return scheme + ":" + href
	default:
		if base == nil {
			return ""
		}
		u, err := url.Parse(href)
		if err != nil {
			return ""
		}
		return base.ResolveReference(u).String()
	}
}

func (h *Handler) injectToolbar(doc *goquery.Document, targetURL string) {
	doc.Find("body").PrependHtml(`<div id="proxy-toolbar-container"></div>`)

	doc.Find("body").AppendHtml(`<script src="` + h.assetURL("toolbar.js") + `" data-target="` + stdhtml.EscapeString(targetURL) + `"></script>`)
}
