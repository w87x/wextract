package crawl

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/w87x/wextract/fetch"
	"github.com/w87x/wextract/internal/llm"
)

func TestNextLink(t *testing.T) {
	cases := []struct {
		name, page, want string
	}{
		{"rel=next", `<a rel="next" href="/list?p=2">2</a>`, "https://x.example/list?p=2"},
		{"next word", `<a href="/list?p=2">next</a>`, "https://x.example/list?p=2"},
		{"arrow word", `<a href="/list?p=2">&rarr;</a>`, "https://x.example/list?p=2"},
		{"page param arithmetic", `<a href="/list?x=1&p=2">2</a>`, "https://x.example/list?x=1&p=2"},
		{"no next", `<a href="/about">about</a>`, ""},
	}
	for _, c := range cases {
		page := fmt.Sprintf(`<html><body><article>%s</article></body></html>`, c.page)
		got := NextLink([]byte(page), "https://x.example/list?p=1")
		if c.want == "" {
			if got != "" {
				t.Errorf("%s: NextLink = %q, want none", c.name, got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s: NextLink = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestPageParamArithmeticOnly(t *testing.T) {
	// a link that bumps p by one but changes another parameter is a
	// different view, not the next page
	page := []byte(`<html><body><a href="/list?p=2&sort=date">date</a></body></html>`)
	if got := NextLink(page, "https://x.example/list?p=1&sort=title"); got != "" {
		t.Errorf("NextLink = %q, want none: other params changed", got)
	}
	// going backwards is not next either
	page = []byte(`<html><body><a href="/list?p=1">1</a></body></html>`)
	if got := NextLink(page, "https://x.example/list?p=2"); got != "" {
		t.Errorf("NextLink = %q, want none: it goes backwards", got)
	}
}

// crawlServer serves a small paginated catalog: p=1..3 then no next link.
func crawlServer() *httptest.Server {
	pages := map[int]string{
		1: "first alpha beta",
		2: "second gamma delta",
		3: "third epsilon zeta",
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := 1
		fmt.Sscanf(r.URL.Query().Get("p"), "%d", &p)
		if p < 1 || p > 3 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body := fmt.Sprintf(`<html><head><title>List %d</title></head><body><article><h1>Page %d</h1><p>%s</p></article>`,
			p, p, pages[p])
		if p < 3 {
			body += fmt.Sprintf(`<a rel="next" href="/list?p=%d">next</a>`, p+1)
		}
		body += `</body></html>`
		w.Write([]byte(body))
	}))
}

func TestCrawlWalk(t *testing.T) {
	srv := crawlServer()
	defer srv.Close()

	// the stub server only listens on 127.0.0.1; localTransport keeps the
	// real-looking URLs while every byte comes from memory
	c := &Crawler{Fetcher: &fetch.Fetcher{Client: &http.Client{Transport: localTransport{srv}}, DisableHeadless: true}}

	res, err := c.Run(context.Background(), Spec{StartURL: srv.URL + "/list?p=1", Mode: "md"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pages) != 3 {
		t.Fatalf("pages = %d (%v), want 3", len(res.Pages), res.Stopped)
	}
	if !strings.Contains(res.MD, "Page 1") || !strings.Contains(res.MD, "Page 3") {
		t.Errorf("merged markdown lost pages:\n%s", res.MD)
	}
}

func TestCrawlMaxPages(t *testing.T) {
	srv := crawlServer()
	defer srv.Close()
	c := &Crawler{Fetcher: &fetch.Fetcher{Client: &http.Client{Transport: localTransport{srv}}, DisableHeadless: true}}

	res, err := c.Run(context.Background(), Spec{StartURL: srv.URL + "/list?p=1", Mode: "md", MaxPages: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pages) != 2 {
		t.Fatalf("pages = %d, want the cap of 2", len(res.Pages))
	}
	if !strings.Contains(res.Stopped, "cap") {
		t.Errorf("stopped = %q, want the cap phrase", res.Stopped)
	}
}

func TestCrawlStopsOnDuplicate(t *testing.T) {
	// every next link points at the same content: the dedup ends the walk
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><body><article><p>the very same words every time</p></article><a rel="next" href="/loop?p=2">next</a></body></html>`))
	}))
	defer srv.Close()
	c := &Crawler{Fetcher: &fetch.Fetcher{Client: &http.Client{Transport: localTransport{srv}}, DisableHeadless: true}}

	res, err := c.Run(context.Background(), Spec{StartURL: srv.URL + "/loop", Mode: "md", MaxPages: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pages) != 1 {
		t.Errorf("pages = %d, want the dedup to stop at 1 (stopped: %s)", len(res.Pages), res.Stopped)
	}
}

func TestCrawlEntities(t *testing.T) {
	srv := crawlServer()
	defer srv.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"[{\"title\":\"p1 book\"}]"}}]}`))
	}))
	defer llmSrv.Close()

	c := &Crawler{
		Fetcher: &fetch.Fetcher{Client: &http.Client{Transport: localTransport{srv}}, DisableHeadless: true},
		LLM:     llm.New(llm.Config{URL: llmSrv.URL, Model: "m"}),
	}
	res, err := c.Run(context.Background(), Spec{
		StartURL: srv.URL + "/list?p=1", Mode: "entities",
		What: "all book titles", MaxPages: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entities) != 1 || res.Entities[0]["title"] != "p1 book" {
		t.Errorf("entities = %#v", res.Entities)
	}
}

func TestStopForDate(t *testing.T) {
	until := parseUntil("2020-01-01")
	stop, why := stopForDate([]map[string]any{{"published": "2019-05-01"}}, until)
	if !stop || why == "" {
		t.Errorf("stop = %v (%q), want the date floor to bite", stop, why)
	}
	stop, _ = stopForDate([]map[string]any{{"published": "2024-05-01"}}, until)
	if stop {
		t.Error("a date after the floor must not stop the walk")
	}
	stop, _ = stopForDate([]map[string]any{{"name": "no dates here"}}, until)
	if stop {
		t.Error("entities without dates must not stop the walk")
	}
	if _, why := stopForDate(nil, until); why != "" {
		t.Error("no entities means no opinion")
	}
}

// localTransport keeps hostnames but dials the local test server — the
// crawler sees real URLs (absolute next links resolve against them) while
// every byte comes from memory. Every test fetcher also sets
// DisableHeadless: CI runners ship a real Chrome, and a js-shell-shaped
// fixture would otherwise escalate to a live browser launch.
type localTransport struct{ srv *httptest.Server }

func (t localTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	orig := r.URL.Host
	r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(t.srv.URL, "http://")
	resp, err := http.DefaultTransport.RoundTrip(r)
	r.URL.Scheme, r.URL.Host = "https", orig
	return resp, err
}

// hostFetcher proves a host can feed the walk from its own source: it
// counts fetches instead of touching the network, exactly what an
// adopting project would wrap around its own ladder.
type hostFetcher struct {
	pages   map[string]string
	fetched []string
}

func (h *hostFetcher) Fetch(ctx context.Context, rawURL string) (*fetch.Result, error) {
	h.fetched = append(h.fetched, rawURL)
	body, ok := h.pages[strings.TrimSuffix(rawURL, "/p2")]
	if !ok {
		return nil, fmt.Errorf("no fixture for %s", rawURL)
	}
	return &fetch.Result{HTML: []byte(body), FinalURL: rawURL, Method: "host"}, nil
}
func (h *hostFetcher) HeadlessAvailable() bool { return false }
func (h *hostFetcher) ClickNext(ctx context.Context, rawURL string, maxPresses int, onPage func([]byte, string)) (int, string) {
	return 0, "host has no browser"
}

func TestCrawlRunsOnAHostFetcher(t *testing.T) {
	h := &hostFetcher{pages: map[string]string{
		"https://host.example/list": `<html><body><main><p>one</p><a rel="next" href="/list/p2">next</a></main></body></html>`,
		// p2 strips to the same fixture: its next points back, and the loop guard ends the walk
		"https://host.example/list/p2": `<html><body><main><p>one</p><a rel="next" href="/list">next</a></main></body></html>`,
	}}
	c := &Crawler{Fetcher: h}
	res, err := c.Run(context.Background(), Spec{StartURL: "https://host.example/list", Mode: "md"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pages) < 1 || !strings.Contains(res.Pages[0].MD, "one") {
		t.Errorf("pages = %+v", res.Pages)
	}
	if len(res.Methods) == 0 || res.Methods[0] != "host" {
		t.Errorf("methods = %v", res.Methods)
	}
}

func TestEntitiesModeWithoutLLMIsAnErrorNotAPanic(t *testing.T) {
	h := &hostFetcher{pages: map[string]string{
		"https://host.example/": `<html><body><main><p>one</p></main></body></html>`,
	}}
	c := &Crawler{Fetcher: h}
	if _, err := c.Run(context.Background(), Spec{StartURL: "https://host.example/", Mode: "entities", What: "titles"}); err == nil {
		t.Error("expected a clear error, got success (or a panic survived)")
	}
}
