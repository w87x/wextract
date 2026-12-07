package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/w87x/wextract/internal/fetch"
	"github.com/w87x/wextract/internal/llm"
	"github.com/w87x/wextract/internal/store"
)

// testEnv is a whole service against in-memory stubs: pages come from a
// local httptest site, entities from a local chat endpoint, state from a
// temp SQLite file. No network, no browser, no flaresolverr.
type testEnv struct {
	srv  *httptest.Server
	api  *httptest.Server
	site *httptest.Server
	llm  *httptest.Server
	st   *store.Store
}

func newTestEnv(t *testing.T, withLLM bool) *testEnv {
	t.Helper()
	env := &testEnv{}

	// the site being extracted: a plain page and a paginated list
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><title>The Page</title></head><body><article><p>` +
			strings.Repeat("real article body text for the extraction. ", 10) +
			`</p></article></body></html>`))
	})
	mux.HandleFunc("/list", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("p")
		body := fmt.Sprintf(`<html><head><title>List %s</title></head><body><article><p>items on page %s</p></article>`, p, p)
		if p == "1" {
			body += `<a rel="next" href="/list?p=2">next</a>`
		}
		body += `</body></html>`
		w.Write([]byte(body))
	})
	env.site = httptest.NewServer(mux)
	t.Cleanup(env.site.Close)

	if withLLM {
		env.llm = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"choices":[{"message":{"content":"[{\"title\":\"Book A\",\"code\":\"a1\"}]"}}]}`))
		}))
		t.Cleanup(env.llm.Close)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	env.st = st
	t.Cleanup(func() { st.Close() })

	fetcher := &fetch.Fetcher{Client: &http.Client{Transport: siteTransport{env.site}}, DisableHeadless: true}
	var client *llm.Client
	if withLLM {
		client = llm.New(llm.Config{URL: env.llm.URL, Model: "test"})
	}
	env.api = httptest.NewServer(New(st, fetcher, client).Routes())
	t.Cleanup(env.api.Close)
	return env
}

// siteTransport routes every URL to the stub site.
type siteTransport struct{ srv *httptest.Server }

func (t siteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(t.srv.URL, "http://")
	return http.DefaultTransport.RoundTrip(r)
}

func getJSON(t *testing.T, url string, out any) *http.Response {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	if out != nil {
		json.NewDecoder(res.Body).Decode(out)
	}
	return res
}

func TestGetReturnsMarkdown(t *testing.T) {
	env := newTestEnv(t, false)
	res, err := http.Get(env.api.URL + "/get?url=https://site.example/page")
	if err != nil {
		t.Fatal(err)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
		t.Errorf("content type = %q", ct)
	}
	body := make([]byte, 4096)
	n, _ := res.Body.Read(body)
	md := string(body[:n])
	if !strings.Contains(md, "real article body text") {
		t.Errorf("markdown = %.120s", md)
	}
	if res.Header.Get("X-Extraction-Id") == "" {
		t.Error("the extraction id header is missing")
	}
}

func TestGetWithoutURLOpensUI(t *testing.T) {
	env := newTestEnv(t, false)
	res, err := http.Get(env.api.URL + "/get")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want the UI page", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content type = %q, want html", ct)
	}
}

func TestGetWithEntities(t *testing.T) {
	env := newTestEnv(t, true)
	q := url.Values{}
	q.Set("url", "https://site.example/page")
	q.Set("what", "all book titles and codes")
	var out struct {
		ID       int64            `json:"id"`
		Entities []map[string]any `json:"entities"`
		MD       string           `json:"md"`
	}
	res := getJSON(t, env.api.URL+"/get?"+q.Encode(), &out)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	if len(out.Entities) != 1 || out.Entities[0]["code"] != "a1" {
		t.Errorf("entities = %#v", out.Entities)
	}
	if !strings.Contains(out.MD, "real article body text") {
		t.Errorf("md missing: %.80s", out.MD)
	}
}

func TestGetEntitiesUnconfigured(t *testing.T) {
	env := newTestEnv(t, false) // no llm
	res := getJSON(t, env.api.URL+"/get?url=https://site.example/page&what=titles", nil)
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 — the honest answer when the tier is off", res.StatusCode)
	}
}

func TestCrawlRoundTrip(t *testing.T) {
	env := newTestEnv(t, false)
	body, _ := json.Marshal(map[string]any{
		"url": "https://site.example/list?p=1", "mode": "md", "max_pages": 5,
	})
	res, err := http.Post(env.api.URL+"/crawl", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var started struct{ ID int64 }
	json.NewDecoder(res.Body).Decode(&started)
	if res.StatusCode != http.StatusAccepted || started.ID == 0 {
		t.Fatalf("status = %d id = %d", res.StatusCode, started.ID)
	}

	// the walk runs in a goroutine; poll until it lands
	var e struct {
		Status string `json:"status"`
		Pages  int    `json:"pages"`
		MD     string `json:"md"`
		Spec   string `json:"spec"`
	}
	for i := 0; i < 100; i++ {
		getJSON(t, fmt.Sprintf("%s/extractions/%d", env.api.URL, started.ID), &e)
		if e.Status != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if e.Status != "done" {
		t.Fatalf("status = %q, want done", e.Status)
	}
	if e.Pages != 2 {
		t.Errorf("pages = %d, want 2 (the stub list has two pages)", e.Pages)
	}
	if e.Spec == "" {
		t.Error("the spec was not stored — refresh could not replay the crawl")
	}
}

func TestCrawlValidation(t *testing.T) {
	env := newTestEnv(t, false)
	for _, body := range []string{
		`{}`,
		`{"url":"https://x.example/","mode":"weird"}`,
		`{"url":"https://x.example/","mode":"entities"}`,
	} {
		res, err := http.Post(env.api.URL+"/crawl", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, res.StatusCode)
		}
	}
	// entities crawl without a configured llm is a 503, not a silent md crawl
	res, _ := http.Post(env.api.URL+"/crawl", "application/json",
		strings.NewReader(`{"url":"https://x.example/","mode":"entities","what":"titles"}`))
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", res.StatusCode)
	}
}

func TestListDeleteRefresh(t *testing.T) {
	env := newTestEnv(t, false)
	getJSON(t, env.api.URL+"/get?url=https://site.example/page", nil)

	var rows []store.Extraction
	getJSON(t, env.api.URL+"/extractions", &rows)
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	id := rows[0].ID

	// refresh updates in place, same id
	res, err := http.Post(fmt.Sprintf("%s/extractions/%d/refresh", env.api.URL, id), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var updated store.Extraction
	json.NewDecoder(res.Body).Decode(&updated)
	if updated.ID != id || updated.Status != "done" {
		t.Errorf("refresh broke the row: %#v", updated)
	}

	// unknown id is a 404
	res2, _ := http.Post(env.api.URL+"/extractions/999/refresh", "", nil)
	if res2.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", res2.StatusCode)
	}

	// delete, then the list is empty
	req, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/extractions/%d", env.api.URL, id), nil)
	dres, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if dres.StatusCode != http.StatusNoContent {
		t.Errorf("delete status = %d", dres.StatusCode)
	}
	getJSON(t, env.api.URL+"/extractions", &rows)
	if len(rows) != 0 {
		t.Errorf("rows after delete = %d", len(rows))
	}
}

func TestUIAndHealth(t *testing.T) {
	env := newTestEnv(t, false)
	res := getJSON(t, env.api.URL+"/", nil)
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("root content type = %q", ct)
	}
	var h struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
	}
	getJSON(t, env.api.URL+"/healthz", &h)
	if !h.OK || h.Version == "" {
		t.Errorf("healthz = %#v", h)
	}
}
