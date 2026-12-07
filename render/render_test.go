package render

import (
	"strings"
	"testing"
)

func TestPageMarkdown(t *testing.T) {
	html := []byte(`<html><head><title>Books</title></head><body>
	<nav><a href="/about">About</a> <a href="/legal">Legal</a></nav>
	<article><h1>Catalog</h1><p>Three good books.</p>
	<ul><li><a href="/b/1">One</a></li><li><a href="/b/2">Two</a></li></ul>
	<table><tr><th>Title</th><th>Code</th></tr><tr><td>A</td><td>x-1</td></tr></table>
	</article>
	<footer><a href="https://ads.example.com/track">ad</a></footer>
	</body></html>`)
	p := Page(html, "https://site.example/books")
	if p.Title != "Catalog" { // the visible h1 wins over the tab title
		t.Errorf("title = %q", p.Title)
	}
	for _, want := range []string{"# Catalog", "Three good books", "[One](https://site.example/b/1)", "[Two](https://site.example/b/2)"} {
		if !strings.Contains(p.MD, want) {
			t.Errorf("markdown missing %q:\n%s", want, p.MD)
		}
	}
	// absolute links, not relative ones
	if strings.Contains(p.MD, "](/b/1)") {
		t.Errorf("links were not made absolute:\n%s", p.MD)
	}
}

func TestPageDropsChrome(t *testing.T) {
	html := []byte(`<html><body><main><p>content</p></main>
	<nav>navstuff navstuff navstuff navstuff navstuff navstuff navstuff navstuff navstuff navstuff navstuff navstuff</nav>
	</body></html>`)
	p := Page(html, "https://x.example/")
	if strings.Contains(p.MD, "navstuff") {
		t.Errorf("navigation survived the readability drop:\n%s", p.MD)
	}
	if !strings.Contains(p.MD, "content") {
		t.Errorf("content was dropped:\n%s", p.MD)
	}
}

func TestLooksLikeChallenge(t *testing.T) {
	cases := map[string]bool{
		`<html><body>Just a moment...</body></html>`:                                true,
		`<html><body>Checking your browser before accessing</body></html>`:          true,
		`<html><body>Enable JavaScript and cookies to continue</body></html>`:       true,
		`<html><body>Attention Required! | Cloudflare</body></html>`:                true,
		`<html><body>cf_chl_prog appeared</body></html>`:                            true,
		`<html><body>An ordinary article about challenges in general</body></html>`: false,
		`<html><body>ok</body></html>`:                                              false,
	}
	for body, want := range cases {
		if got := LooksLikeChallenge([]byte(body)); got != want {
			t.Errorf("LooksLikeChallenge(%q) = %v, want %v", body, got, want)
		}
	}
}

func TestPageOptsNoLinksKeepsText(t *testing.T) {
	html := []byte(`<html><body><article><p>Read <a href="/docs/guide">the guide</a> first.</p></article></body></html>`)
	p := PageOpts(html, "https://site.example/", false)
	// the anchor text survives, the target does not: reading text, not a map
	for _, want := range []string{"Read", "the guide", "first."} {
		if !strings.Contains(p.MD, want) {
			t.Errorf("markdown missing %q:\n%s", want, p.MD)
		}
	}
	if strings.Contains(p.MD, "](/docs/guide)") || strings.Contains(p.MD, "site.example/docs") {
		t.Errorf("link target survived links=false:\n%s", p.MD)
	}
}

func TestTitleFallsBackToTabTitle(t *testing.T) {
	// a listing page with no h1/h2: the tab title is the only title it has
	html := []byte(`<html><head><title>/a</title></head><body><p>Content of /a.</p></body></html>`)
	if p := Page(html, "https://x.example/a"); p.Title != "/a" {
		t.Errorf("title = %q, want the tab title", p.Title)
	}
}
