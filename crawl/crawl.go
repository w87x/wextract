// Package crawl walks paginated content. Pagination on the web comes in
// two dialects — link pagination (?p=2, rel=next anchors) and script
// pagination (a "next" button that mutates the DOM without changing the
// URL) — and the crawler speaks both: link pagination by following
// discovered next-URLs, script pagination by pressing the button in a
// headless browser, exactly like a human would.
//
// Every crawl runs under three honest constraints, because a crawler
// without brakes is a denial-of-service tool aimed at someone else site:
// a page-count cap, a next-press cap, and a date floor that stops the
// walk once extracted entities get older than the operator cares about.
package crawl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/w87x/wextract/fetch"
	"github.com/w87x/wextract/internal/llm"
	"github.com/w87x/wextract/render"
)

// Defaults and hard ceilings. The ceilings exist so a typo in max_pages
// cannot turn into a hundred-thousand-page walk; the operator can raise
// them by configuration only in code, not per request.
const (
	DefaultMaxPages = 10
	MaxMaxPages     = 200
	MaxMaxNext      = 100
)

// Spec is one crawl request.
type Spec struct {
	StartURL  string `json:"url"`
	Mode      string `json:"mode"`       // "md" or "entities"
	What      string `json:"what"`       // entity instruction, entities mode only
	MaxPages  int    `json:"max_pages"`  // hard page-count cap
	MaxNext   int    `json:"max_next"`   // cap on scripted next presses
	UntilDate string `json:"until_date"` // YYYY-MM-DD: stop when entities get older
}

// Page is one visited page of the walk.
type Page struct {
	URL      string
	Title    string
	MD       string
	Entities []map[string]any
}

// Result is the whole walk.
type Result struct {
	Pages    []Page
	MD       string           // merged, page headers between
	Entities []map[string]any // merged across pages
	Methods  []string         // which fetch tier answered each page
	Stopped  string           // human phrase for why the walk ended
}

// Crawler bundles the dependencies a walk needs. Both are interfaces:
// the fetcher and the LLM that ship with this module satisfy them, and
// so can a host with its own fetching ladder or model stack.
type Crawler struct {
	Fetcher Fetcher
	LLM     LLM
}

// Fetcher is the page source a walk runs on. The production
// implementation is *fetch.Fetcher, but the interface exists so a
// host with a richer ladder (per-host learning, guards, archive
// fallback) can feed the walk pages its own way while the crawl
// package keeps the walking logic: next-link detection, caps, dup
// and date stops.
type Fetcher interface {
	Fetch(ctx context.Context, rawURL string) (*fetch.Result, error)
	HeadlessAvailable() bool
	ClickNext(ctx context.Context, rawURL string, maxPresses int, onPage func(html []byte, finalURL string)) (presses int, stopped string)
}

// LLM extracts entities from one page of text mid-walk.
type LLM interface {
	Extract(ctx context.Context, instruction, pageText string) ([]map[string]any, error)
}

// compile-time proof that the shipped implementations still fit.
var (
	_ Fetcher = (*fetch.Fetcher)(nil)
	_ LLM     = (*llm.Client)(nil)
)

// Run walks the pagination. Errors on individual pages end the walk —
// a crawl that silently skips a broken page produces a gap the operator
// cannot see — and the result so far is still returned alongside.
func (c *Crawler) Run(ctx context.Context, spec Spec) (*Result, error) {
	if spec.MaxPages <= 0 {
		spec.MaxPages = DefaultMaxPages
	}
	if spec.MaxPages > MaxMaxPages {
		spec.MaxPages = MaxMaxPages
	}
	if spec.MaxNext > MaxMaxNext {
		spec.MaxNext = MaxMaxNext
	}
	// entities mode without an extractor would panic mid-walk; a clear
	// error up front beats a stack trace ten pages in
	if spec.Mode == "entities" && c.LLM == nil {
		return nil, fmt.Errorf("entities mode needs an LLM")
	}
	var until time.Time
	if spec.UntilDate != "" {
		t, err := time.Parse("2006-01-02", spec.UntilDate)
		if err != nil {
			return nil, fmt.Errorf("until_date must be YYYY-MM-DD: %w", err)
		}
		until = t
	}

	res := &Result{}
	visited := map[string]bool{}

	fetchPage := func(target string) (*Page, []byte, error) {
		fr, err := c.Fetcher.Fetch(ctx, target)
		if err != nil {
			return nil, nil, err
		}
		rendered := render.Page(fr.HTML, fr.FinalURL)
		res.Methods = append(res.Methods, fr.Method)
		return &Page{URL: fr.FinalURL, Title: rendered.Title, MD: rendered.MD}, fr.HTML, nil
	}

	// — link pagination phase: follow next-URLs while they keep being
	// new content. The current URL is the cursor.
	current := spec.StartURL
	for len(res.Pages) < spec.MaxPages {
		if ctx.Err() != nil {
			res.Stopped = "cancelled"
			return res, ctx.Err()
		}
		if visited[current] {
			res.Stopped = "the next link looped back to a visited page"
			break
		}
		visited[current] = true

		p, raw, err := fetchPage(current)
		if err != nil {
			if len(res.Pages) == 0 {
				return nil, err
			}
			res.Stopped = "the next page failed: " + err.Error()
			break
		}
		if dup := contentKey(p.MD); containsKey(res.Pages, dup) {
			res.Stopped = "the next page repeated content already seen"
			// the page is still new in URL terms; do not record it twice
			break
		}
		res.Pages = append(res.Pages, *p)

		if err := c.extract(ctx, spec, p, res); err != nil {
			return res, err
		}
		if stop, why := stopForDate(p.Entities, until); stop {
			res.Stopped = why
			break
		}

		next := NextLink(raw, current)
		if next == "" {
			// no link pagination: script pagination may still apply
			res.Stopped = "no further page link was found"
			break
		}
		current = next
	}

	// — script pagination phase: same page, button presses. Only when
	// the walk has presses budgeted and a browser is available.
	if spec.MaxNext > 0 && len(res.Pages) < spec.MaxPages && c.Fetcher != nil && c.jsCapable() {
		res.Stopped = c.pressNext(ctx, spec, res, visited)
	}

	if res.Stopped == "" {
		res.Stopped = fmt.Sprintf("reached the page cap (%d)", spec.MaxPages)
	}
	res.MD = mergeMD(res.Pages)
	return res, nil
}

// extract runs entity extraction for one page when the mode asks for it.
func (c *Crawler) extract(ctx context.Context, spec Spec, p *Page, res *Result) error {
	if spec.Mode != "entities" {
		return nil
	}
	entities, err := c.LLM.Extract(ctx, spec.What, p.MD)
	if err != nil {
		return fmt.Errorf("entity extraction failed on %s: %w", p.URL, err)
	}
	p.Entities = entities
	res.Entities = append(res.Entities, entities...)
	return nil
}

// jsCapable reports whether the script-pagination phase can run at all.
func (c *Crawler) jsCapable() bool {
	return c.Fetcher != nil && c.Fetcher.HeadlessAvailable()
}

// pressNext handles script pagination: open the last page in headless
// Chromium, find a next-button, press it, harvest the DOM, repeat. The
// walk stops at the first press that changes nothing — an infinite
// scroll that loops would otherwise spin forever.
func (c *Crawler) pressNext(ctx context.Context, spec Spec, res *Result, visited map[string]bool) string {
	// implemented against the fetcher headless tier through a small
	// interface so the crawl package stays testable without a browser:
	// the fetcher exposes ClickNext below
	last := spec.StartURL
	if n := len(res.Pages); n > 0 {
		last = res.Pages[n-1].URL
	}
	presses, stopped := c.Fetcher.ClickNext(ctx, last, spec.MaxNext, func(htmlBytes []byte, finalURL string) {
		if len(res.Pages) >= spec.MaxPages {
			return
		}
		rendered := render.Page(htmlBytes, finalURL)
		if key := contentKey(rendered.MD); containsKey(res.Pages, key) {
			return
		}
		p := Page{URL: finalURL, Title: rendered.Title, MD: rendered.MD}
		if err := c.extract(ctx, spec, &p, res); err != nil {
			res.Stopped = err.Error()
			return
		}
		if stop, why := stopForDate(p.Entities, parseUntil(spec.UntilDate)); stop {
			res.Stopped = why
			return
		}
		res.Pages = append(res.Pages, p)
	})
	if presses > 0 {
		return stopped
	}
	return "script pagination was budgeted but produced no new pages"
}

// NextLink finds the next-page URL in a document: rel=next first (the
// semantic gold standard), then anchors whose visible text or
// aria-label says next in the languages that dominate the web, then
// same-path links whose known page parameter increments.
func NextLink(body []byte, pageURL string) string {
	nodes, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return ""
	}
	base, _ := url.Parse(pageURL)

	type candidate struct {
		href, weight int
		h            string
	}
	var found []candidate
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			var href string
			isNext := false
			for _, a := range n.Attr {
				switch a.Key {
				case "href":
					href = strings.TrimSpace(a.Val)
				case "rel":
					if strings.EqualFold(strings.TrimSpace(a.Val), "next") {
						isNext = true
					}
				case "aria-label", "title":
					if isNextWord(a.Val) {
						isNext = true
					}
				}
			}
			if href != "" && !strings.HasPrefix(href, "#") {
				var text strings.Builder
				collectText(n, &text)
				t := strings.TrimSpace(text.String())
				weight := 0
				if isNext {
					weight = 3
				} else if isNextWord(t) {
					weight = 2
				} else if u, err := base.Parse(href); err == nil && incrementsPageParam(pageURL, u) {
					weight = 1
				}
				if weight > 0 {
					found = append(found, candidate{weight: weight, h: href})
				}
			}
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(nodes)

	best, bestW := "", 0
	for _, c := range found {
		if c.weight > bestW {
			best, bestW = c.h, c.weight
		}
	}
	if best == "" || base == nil {
		return best
	}
	ref, err := base.Parse(best)
	if err != nil || !ref.IsAbs() {
		return ""
	}
	return ref.String()
}

// nextWords are the phrases that mark a next-page control, in English
// and Russian — the two languages whose sites dominate real crawls.
var nextWords = []string{
	"next", "next page", "older", ">", "→", "->", "»",
	"следующая", "далее", "вперёд", "вперед",
}

func isNextWord(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, w := range nextWords {
		if s == w {
			return true
		}
	}
	return false
}

// pageParams are the query parameter names sites use for pagination.
var pageParams = []string{"p", "page", "page_num", "pagenum", "pg", "start", "offset", "from"}

// incrementsPageParam reports whether target is pageURL with one of
// the known page parameters bumped by exactly one — the shape of a
// numeric pagination link.
func incrementsPageParam(pageURL string, target *url.URL) bool {
	src, err := url.Parse(pageURL)
	if err != nil {
		return false
	}
	if src.Host != target.Host || src.Path != target.Path {
		return false
	}
	sq, tq := src.Query(), target.Query()
	for _, key := range pageParams {
		sv, tv := sq.Get(key), tq.Get(key)
		if sv == "" || tv == "" {
			continue
		}
		sn, err1 := strconv.Atoi(sv)
		tn, err2 := strconv.Atoi(tv)
		if err1 == nil && err2 == nil && tn == sn+1 {
			// every other parameter must match, or this is a different view
			for k := range sq {
				if k != key && sq.Get(k) != tq.Get(k) {
					return false
				}
			}
			return true
		}
	}
	return false
}

// stopForDate applies the date floor: when any entity carries a date
// older than until, the walk has passed below the floor the operator
// set. One old date stops the crawl — mixed-date pages are rare and the
// cost of over-stopping is one wasted page at most.
func stopForDate(entities []map[string]any, until time.Time) (bool, string) {
	if until.IsZero() || len(entities) == 0 {
		return false, ""
	}
	for _, e := range entities {
		for k, v := range e {
			lk := strings.ToLower(k)
			if !strings.Contains(lk, "date") && !strings.Contains(lk, "published") &&
				!strings.Contains(lk, "updated") && !strings.Contains(lk, "created") && lk != "at" {
				continue
			}
			s, ok := v.(string)
			if !ok {
				continue
			}
			if d := parseAnyDate(s); !d.IsZero() && d.Before(until) {
				return true, fmt.Sprintf("entities older than %s appeared; the walk stopped", until.Format("2006-01-02"))
			}
		}
	}
	return false, ""
}

var dateFormats = []string{
	"2006-01-02", "2006-01-02T15:04:05Z07:00", time.RFC3339, "02.01.2006", "Jan 2, 2006", "2 January 2006",
}

// parseAnyDate tries the date spellings pages actually carry.
func parseAnyDate(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, f := range dateFormats {
		if t, err := time.Parse(f, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func parseUntil(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, _ := time.Parse("2006-01-02", s)
	return t
}

// contentKey fingerprints page text for duplicate detection.
func contentKey(md string) string {
	h := sha256.Sum256([]byte(md))
	return hex.EncodeToString(h[:])
}

func containsKey(pages []Page, key string) bool {
	for _, p := range pages {
		if contentKey(p.MD) == key {
			return true
		}
	}
	return false
}

func collectText(n *html.Node, sb *strings.Builder) {
	if n.Type == html.TextNode {
		sb.WriteString(n.Data)
		sb.WriteString(" ")
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		collectText(ch, sb)
	}
}

// mergeMD concatenates pages with headers identifying each source URL.
func mergeMD(pages []Page) string {
	var sb strings.Builder
	for i, p := range pages {
		if i > 0 {
			sb.WriteString("\n\n---\n\n")
		}
		fmt.Fprintf(&sb, "## Page %d: %s\n\n", i+1, p.URL)
		sb.WriteString(p.MD)
	}
	return sb.String()
}
