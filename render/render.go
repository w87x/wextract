// Package render turns fetched HTML into readable Markdown. This is the
// heart of wextract: every output — brief page, full crawl, entity
// extraction input — flows through this conversion, so it is written as
// a plain DOM walk with no dependency beyond x/net/html, and it errs on
// the side of readable text over faithful structure. A page that
// converts into a wall of boilerplate has not been extracted; stripping
// nav, footer, scripts and chrome is part of the job, not an option.
package render

import (
	"bytes"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// dropTags lists elements whose entire subtree is boilerplate: scripts,
// styles, page chrome and interactive scaffolding that carry no content.
// The judgment call is iframe: frames are usually ads or embeds, and a
// link to the embedded page says more than an empty box.
var dropTags = map[string]bool{
	"script": true, "style": true, "noscript": true, "nav": true,
	"header": true, "footer": true, "aside": true, "form": true,
	"iframe": true, "svg": true, "template": true, "button": true,
	"select": true, "canvas": true, "video": true, "audio": true,
}

// blockTags lists elements that force a paragraph boundary around them.
// Inline text inside them still flows, but the blocks themselves start
// on fresh lines.
var blockTags = map[string]bool{
	"p": true, "div": true, "section": true, "article": true, "main": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "li": true, "blockquote": true, "pre": true,
	"table": true, "tr": true, "hr": true, "figure": true, "figcaption": true,
	"dl": true, "dt": true, "dd": true, "details": true, "summary": true,
}

// Result carries one rendered page: the Markdown body and the small
// facts every caller wants alongside it.
type Result struct {
	Title string
	MD    string
	Links []Link
}

// Link is one anchor found in the document, resolved absolute.
type Link struct {
	Text string
	URL  string
}

// Page converts an HTML document to Markdown. baseURL resolves relative
// links and images; empty is allowed and leaves them as written.
func Page(body []byte, baseURL string) Result {
	return PageOpts(body, baseURL, true)
}

// PageOpts is Page with anchor rendering chosen: links=false keeps the
// anchor text and drops the target — plain reading text, what a
// summary or a watcher wants rather than a map of where everything
// points.
func PageOpts(body []byte, baseURL string, links bool) Result {
	nodes, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		// a page that does not parse is still text worth having
		return Result{MD: string(body)}
	}
	base, _ := url.Parse(baseURL)

	ctx := &ctx{base: base, links: map[string]bool{}, emitLinks: links}
	root := ctx.bodyOf(nodes)
	var sb strings.Builder
	ctx.walk(&sb, root, false)

	md := collapseBlank(sb.String())
	// a page with no h1/h2 still deserves a title: fall back to the tab title
	// rather than reporting nothing
	if ctx.title == "" {
		ctx.title = Title(body)
	}
	res := Result{Title: ctx.title, MD: md, Links: ctx.linkList}
	return res
}

// ctx carries per-document state through the walk.
type ctx struct {
	base      *url.URL
	title     string
	links     map[string]bool
	emitLinks bool
	linkList  []Link
}

// bodyOf digs out the body element (html.Parse always produces a full
// document tree even for fragments).
func (c *ctx) bodyOf(n *html.Node) *html.Node {
	var find func(n *html.Node) *html.Node
	find = func(n *html.Node) *html.Node {
		if n.Type == html.ElementNode && n.Data == "body" {
			return n
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			if r := find(ch); r != nil {
				return r
			}
		}
		return nil
	}
	if r := find(n); r != nil {
		return r
	}
	return n
}

// walk emits the node and its subtree. pre marks whether the current
// subtree is inside <pre>, where whitespace is significant and must not
// be collapsed.
func (c *ctx) walk(sb *strings.Builder, n *html.Node, pre bool) {
	if n.Type == html.CommentNode {
		return
	}
	if n.Type == html.ElementNode && dropTags[n.Data] {
		// one exception: keep iframe src as a bare link line, because
		// the embedded page is real content even when the box is not
		if n.Data == "iframe" {
			if src := attr(n, "src"); src != "" && c.resolve(src) != "" {
				fmt.Fprintf(sb, "\n[embedded: %s](%s)\n\n", c.resolve(src), c.resolve(src))
			}
		}
		if n.Data == "video" || n.Data == "audio" {
			for _, s := range sources(n) {
				fmt.Fprintf(sb, "\n[%s: %s](%s)\n\n", n.Data, c.resolve(s), c.resolve(s))
			}
		}
		return
	}

	switch n.Type {
	case html.TextNode:
		c.text(sb, n, pre)
		return
	case html.DocumentNode, html.ElementNode:
	default:
		return
	}

	switch n.Data {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		c.heading(sb, n)
		return
	case "a":
		c.anchor(sb, n)
		return
	case "img":
		c.image(sb, n)
		return
	case "li":
		c.listItem(sb, n)
		return
	case "pre":
		c.preBlock(sb, n)
		return
	case "br":
		sb.WriteString("  \n")
		return
	case "hr":
		sb.WriteString("\n---\n\n")
		return
	case "table":
		c.table(sb, n)
		return
	}

	if blockTags[n.Data] {
		sb.WriteString("\n\n")
	}
	if n.Data == "code" || n.Data == "kbd" {
		sb.WriteString("`")
	}
	c.children(sb, n, pre || n.Data == "pre")
	if n.Data == "code" || n.Data == "kbd" {
		sb.WriteString("`")
	}
	if blockTags[n.Data] {
		sb.WriteString("\n\n")
	}
}

func (c *ctx) children(sb *strings.Builder, n *html.Node, pre bool) {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		c.walk(sb, ch, pre)
	}
}

// text emits a text node: verbatim inside pre, whitespace-collapsed
// outside.
func (c *ctx) text(sb *strings.Builder, n *html.Node, pre bool) {
	if pre {
		sb.WriteString(n.Data)
		return
	}
	t := strings.Join(strings.Fields(n.Data), " ")
	if t == "" {
		return
	}
	sb.WriteString(t)
	if !strings.HasSuffix(t, " ") {
		// give the next inline element room to breathe; extra spaces
		// between words are collapsed later anyway
		sb.WriteString(" ")
	}
}

// heading emits #-prefixed headings, with the trailing newline count
// that keeps the following text from gluing onto the heading line.
func (c *ctx) heading(sb *strings.Builder, n *html.Node) {
	level := 0
	if _, err := fmt.Sscanf(n.Data, "h%d", &level); err != nil {
		level = 1
	}
	var inner strings.Builder
	c.children(&inner, n, false)
	sb.WriteString("\n\n")
	if c.title == "" && level <= 2 {
		c.title = strings.TrimSpace(inner.String())
	}
	sb.WriteString(strings.Repeat("#", level))
	sb.WriteString(" ")
	sb.WriteString(strings.TrimSpace(inner.String()))
	sb.WriteString("\n\n")
}

// anchor emits [text](href) and records the link. Links with no href
// degrade to plain text — an anchor without a target is emphasis, not
// a link.
func (c *ctx) anchor(sb *strings.Builder, n *html.Node) {
	var inner strings.Builder
	c.children(&inner, n, false)
	text := strings.TrimSpace(inner.String())
	if text == "" {
		if img := firstDescendant(n, "img"); img != nil {
			text = strings.TrimSpace(attr(img, "alt"))
		}
	}
	href := c.resolve(attr(n, "href"))
	if href == "" || !c.emitLinks {
		sb.WriteString(text)
		return
	}
	c.recordLink(text, href)
	if text == "" {
		sb.WriteString(href)
		return
	}
	fmt.Fprintf(sb, "[%s](%s)", text, href)
}

func (c *ctx) image(sb *strings.Builder, n *html.Node) {
	src := c.resolve(attr(n, "src"))
	if src == "" {
		return
	}
	alt := strings.TrimSpace(attr(n, "alt"))
	fmt.Fprintf(sb, "![%s](%s)", alt, src)
}

// listItem emits one list item. Nested lists inside the item keep
// their indentation through the newline structure Markdown requires.
func (c *ctx) listItem(sb *strings.Builder, n *html.Node) {
	var inner strings.Builder
	c.children(&inner, n, false)
	sb.WriteString("\n- ")
	sb.WriteString(strings.TrimSpace(inner.String()))
	sb.WriteString("\n")
}

// preBlock emits fenced code, contents verbatim.
func (c *ctx) preBlock(sb *strings.Builder, n *html.Node) {
	var inner strings.Builder
	c.children(&inner, n, true)
	body := inner.String()
	if body == "" {
		return
	}
	sb.WriteString("\n```\n")
	sb.WriteString(body)
	sb.WriteString("\n```\n\n")
}

// table emits a GFM pipe table: header row, separator, body rows. A
// table with no rows emits nothing.
func (c *ctx) table(sb *strings.Builder, n *html.Node) {
	var rows [][]string
	var collect func(n *html.Node)
	collect = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "tr" {
			var cells []string
			for td := n.FirstChild; td != nil; td = td.NextSibling {
				if td.Type != html.ElementNode || (td.Data != "td" && td.Data != "th") {
					continue
				}
				var inner strings.Builder
				c.children(&inner, td, false)
				cells = append(cells, strings.Join(strings.Fields(inner.String()), " "))
			}
			rows = append(rows, cells)
			return
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			collect(ch)
		}
	}
	collect(n)
	if len(rows) == 0 {
		return
	}
	sb.WriteString("\n\n")
	for i, row := range rows {
		sb.WriteString("|")
		for _, cell := range row {
			fmt.Fprintf(sb, " %s |", cell)
		}
		sb.WriteString("\n")
		if i == 0 {
			sb.WriteString("|")
			for range row {
				sb.WriteString(" --- |")
			}
			sb.WriteString("\n")
		}
	}
	sb.WriteString("\n\n")
}

// resolve maps a possibly relative URL onto an absolute one against the
// page base. Empty stays empty; the caller decides what that means.
func (c *ctx) resolve(href string) string {
	href = strings.TrimSpace(href)
	if href == "" || c.base == nil {
		return href
	}
	if strings.HasPrefix(href, "#") || strings.HasPrefix(href, "javascript:") ||
		strings.HasPrefix(href, "mailto:") || strings.HasPrefix(href, "tel:") {
		return ""
	}
	ref, err := c.base.Parse(href)
	if err != nil || !ref.IsAbs() {
		return href
	}
	return ref.String()
}

// recordLink remembers a link for the Links slice, first occurrence
// only, in document order.
func (c *ctx) recordLink(text, href string) {
	if c.links[href] {
		return
	}
	c.links[href] = true
	c.linkList = append(c.linkList, Link{Text: text, URL: href})
}

// Text extracts the visible text of a document (no Markdown), used by
// the crawler for cheap heuristics on raw HTML.
func Text(body []byte) string {
	nodes, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return string(body)
	}
	var sb strings.Builder
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && dropTags[n.Data] {
			return
		}
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
			sb.WriteString(" ")
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(nodes)
	return strings.Join(strings.Fields(sb.String()), " ")
}

// Title digs the <title> out of a document without a full render.
func Title(body []byte) string {
	nodes, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return ""
	}
	var find func(n *html.Node) string
	find = func(n *html.Node) string {
		if n.Type == html.ElementNode && n.Data == "title" {
			var sb strings.Builder
			for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
				if ch.Type == html.TextNode {
					sb.WriteString(ch.Data)
				}
			}
			return strings.TrimSpace(sb.String())
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			if t := find(ch); t != "" {
				return t
			}
		}
		return ""
	}
	return find(nodes)
}

// collapseBlank squashes runs of blank lines into one, trims edges, and
// pulls spacing after list markers tight — the output of a DOM walk
// is structurally right but typographically loose.
func collapseBlank(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, strings.TrimRight(l, " \t"))
			continue
		}
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
			continue
		}
		out = append(out, "")
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n") + "\n"
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return strings.TrimSpace(a.Val)
		}
	}
	return ""
}

func sources(n *html.Node) []string {
	var out []string
	if s := attr(n, "src"); s != "" {
		out = append(out, s)
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == html.ElementNode && ch.Data == "source" {
			if s := attr(ch, "src"); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func firstDescendant(n *html.Node, tag string) *html.Node {
	var find func(n *html.Node) *html.Node
	find = func(n *html.Node) *html.Node {
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			if ch.Type == html.ElementNode && ch.Data == tag {
				return ch
			}
			if r := find(ch); r != nil {
				return r
			}
		}
		return nil
	}
	return find(n)
}

// LooksLikeChallenge reports whether an HTML body is a bot challenge
// rather than content — the markers Cloudflare and friends leave. The
// fetcher uses this to decide escalation (headless, then FlareSolverr).
func LooksLikeChallenge(body []byte) bool {
	s := string(body)
	for _, marker := range []string{
		"cf-browser-verification", "cf_chl_prog", "Just a moment...",
		"Checking your browser before accessing", "Enable JavaScript and cookies to continue",
		"Attention Required! | Cloudflare", "__cf_chl_jschl_tk__",
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// humanBytes of a page, for store notes. Kept tiny on purpose.
func humanBytes(n int64) string {
	if n < 1024 {
		return strconv.FormatInt(n, 10) + " B"
	}
	if n < 1024*1024 {
		return strconv.FormatInt(n/1024, 10) + " KiB"
	}
	return strconv.FormatInt(n/(1024*1024), 10) + " MiB"
}

// joinPath is a small helper for callers building URLs.
func joinPath(base, elem string) string {
	return path.Join(base, elem)
}
