package proxy

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/css"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/chromedp"
)

// 実ブラウザではイベント順が毎回変わるため、逆順の入力も固定して検証する。
func TestStylesheetDocumentOrder(t *testing.T) {
	doc := documentSnapshot{owners: map[cdp.BackendNodeID]stylesheetOwner{
		9: {order: 0}, 3: {order: 1},
	}}
	headers := []*css.StyleSheetHeader{{OwnerNode: 3}, {OwnerNode: 9}}
	sheets := []stylesheet{{text: "nav{color:red}", media: "print"}, {text: "nav{color:blue}"}}
	want := []stylesheet{sheets[1], sheets[0]}
	got, err := inlineImports(t.Context(), headers, sheets, doc, cssSources{})
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v, err=%v", got, want, err)
	}
}

// 加工済み HTML を別タブで開き、読み込み順や開発用の別名に依存せず
// 元の指定が画面と印刷の両方に適用されることを確認する。
func TestStylesheetCascade(t *testing.T) {
	const (
		red   = "rgb(255, 0, 0)"
		blue  = "rgb(0, 0, 255)"
		alias = "/*# sourceURL=webpack:///same.css */"
	)
	cases := []struct {
		name, head, screen, print string
		incomplete                bool
	}{
		{"links", `<link rel="stylesheet" href="/slow.css"><link rel="stylesheet" href="/red.css">`, red, red, false},
		{"mixed", `<link rel="stylesheet" href="/slow.css"><style media="screen">nav{color:red}</style>`, red, blue, false},
		{"dynamic", `<base href="/css/"><script>const s=document.createElement("style");
			s.textContent='@import "red.css";'; document.head.append(s)</script>`, red, red, false},
		{"written", `<script>document.write('<style>@import "/red.css";</style>')</script>`, red, red, false},
		{"aliased-link", `<link rel="stylesheet" href="/redirect.css#parent">`, red, red, false},
		{"nested", `<style>@import "/redirect.css#parent" screen; @import "/blue.css" print;</style>`, red, blue, false},
		{"aliased-fragment", `<style>@import "/css/red.css#one"; @import "/blue.css#two" print;</style>`, red, blue, false},
		{"query", `<style>@import "  /red.css?q=日本 語'#one  ";</style>`, red, red, false},
		{"invalid", `<style>@import "http://[bad/"; @import "/red.css" print; @media screen{nav{color:blue}}</style>`, blue, red, true},
		{"missing", `<style>@import "/missing.css"; @import "/red.css" print; @media screen{nav{color:blue}}</style>`, blue, red, true},
	}
	mux := http.NewServeMux()
	for _, tc := range cases {
		mux.HandleFunc("/"+tc.name, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<!doctype html><head>"+tc.head+"</head><nav>sample</nav>")
		})
	}
	mux.HandleFunc("/redirect.css", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/css/parent.css", http.StatusFound)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		switch r.URL.Path {
		case "/slow.css":
			time.Sleep(100 * time.Millisecond)
			fmt.Fprint(w, "nav{color:blue}")
		case "/red.css":
			fmt.Fprint(w, "nav{color:red}")
		case "/css/parent.css":
			fmt.Fprint(w, `@import "red.css#child";`+alias)
		case "/css/red.css":
			fmt.Fprint(w, "nav{color:red}"+alias)
		case "/blue.css":
			fmt.Fprint(w, "nav{color:blue}"+alias)
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	allocator, stop := chromedp.NewExecAllocator(t.Context(), append(chromedp.DefaultExecAllocatorOptions[:], chromedp.NoSandbox)...)
	defer stop()
	browser, closeBrowser := chromedp.NewContext(allocator)
	defer closeBrowser()
	if err := chromedp.Run(browser); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tab, closeTab := chromedp.NewContext(browser)
			defer closeTab()
			ctx, cancel := context.WithTimeout(tab, 8*time.Second)
			defer cancel()
			target := server.URL + "/" + tc.name
			result, err := renderPage(ctx, target, defaultUserAgent, false, false)
			if err != nil {
				t.Fatal(err)
			}
			if (result.headers == nil) != tc.incomplete {
				t.Errorf("unexpected cache eligibility: %v", result.headers != nil)
			}
			out, err := NewHandler(t.Context()).processHTML(result.html, target, result.css, false)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out, "@import") {
				t.Errorf("unresolved import: %v", result.css)
			}
			view, closeView := chromedp.NewContext(ctx)
			defer closeView()
			if err := chromedp.Run(view, chromedp.Navigate("data:text/html;base64,"+base64.StdEncoding.EncodeToString([]byte(out)))); err != nil {
				t.Fatal(err)
			}
			for medium, want := range map[string]string{"screen": tc.screen, "print": tc.print} {
				var got string
				if err := chromedp.Run(view, emulation.SetEmulatedMedia().WithMedia(medium), chromedp.Evaluate(`getComputedStyle(document.querySelector("nav")).color`, &got)); err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("%s: got %q, want %q, css=%v", medium, got, want, result.css)
				}
			}
		})
	}
}
