package fetch

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// stubTransport routes every request to the test server, whatever URL
// the code under test asked for — the ladder sees a real HTTP round trip
// without any network.
type stubTransport struct{ srv *httptest.Server }

func (t stubTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	scheme, host := r.URL.Scheme, r.URL.Host
	r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(t.srv.URL, "http://")
	resp, err := http.DefaultTransport.RoundTrip(r)
	r.URL.Scheme, r.URL.Host = scheme, host
	return resp, err
}

func stubFetcher(srv *httptest.Server, mut ...func(*Fetcher)) *Fetcher {
	// DisableHeadless: CI runners ship a real Chrome, and these tests
	// assert the ladder shape — the headless tier must be deterministically
	// off no matter what the host has installed.
	f := &Fetcher{Client: &http.Client{Transport: stubTransport{srv}}, DisableHeadless: true}
	for _, m := range mut {
		m(f)
	}
	return f
}

func TestPlainHTTPPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html><head><title>Doc</title></head><body><article><p>" +
			strings.Repeat("enough body text to not look like a JS shell. ", 12) +
			"</p></article></body></html>"))
	}))
	defer srv.Close()

	f := stubFetcher(srv)
	res, err := f.Fetch(context.Background(), "https://any.example/page")
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != TierHTTP {
		t.Errorf("a plain page must be answered by the http tier, got %s", res.Method)
	}
	if !strings.Contains(string(res.HTML), "enough body text") {
		t.Errorf("body lost: %.80s", res.HTML)
	}
}

func TestChallengeNeedsMagic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html><body>Just a moment...</body></html>"))
	}))
	defer srv.Close()

	// no flare, no browser: the ladder must refuse honestly, not return the challenge page as content
	f := stubFetcher(srv)
	if _, err := f.Fetch(context.Background(), "https://locked.example/"); err == nil {
		t.Fatal("a challenge with no solving tier must be an error")
	} else if !strings.Contains(err.Error(), "challenge") {
		t.Errorf("error = %v", err)
	}
}

func TestChallengeSolvedByFlare(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html><body>Just a moment...</body></html>"))
	}))
	defer page.Close()

	flare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1" {
			t.Errorf("flare path = %q", r.URL.Path)
		}
		io.WriteString(w, `{"status":"ok","message":"solved","solution":{"url":"https://locked.example/","response":"<html><body><article>solved page with plenty of real content words here</article></body></html>"}}`)
	}))
	defer flare.Close()

	f := stubFetcher(page, func(f *Fetcher) { f.FlareSolverr = flare.URL })
	res, err := f.Fetch(context.Background(), "https://locked.example/")
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != TierFlare {
		t.Errorf("a challenge with flare configured must be answered by flare, got %s", res.Method)
	}
	if !strings.Contains(string(res.HTML), "solved page") {
		t.Errorf("flare html lost: %.80s", res.HTML)
	}
}

func TestJSShellFallsBack(t *testing.T) {
	// a JS shell with no browser and no flare: plain HTTP still returns what it got
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><script src="/app.js"></script></head><body><div id="root"></div></body></html>`))
	}))
	defer srv.Close()

	f := stubFetcher(srv)
	res, err := f.Fetch(context.Background(), "https://spa.example/")
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != TierHTTP {
		t.Errorf("expected the honest http fallback, got %s", res.Method)
	}
}

func TestChromePathOverride(t *testing.T) {
	f := &Fetcher{ChromeBin: "/nonexistent/chrome"}
	if got := f.chromePath(); got != "/nonexistent/chrome" {
		t.Errorf("explicit override must win, got %q", got)
	}
	// auto-detect on a machine without a browser: empty, not an error
	if got := (&Fetcher{}).chromePath(); got != "" && !strings.HasPrefix(got, "/") {
		t.Errorf("unexpected chrome path %q", got)
	}
}

func TestHeadlessAvailable(t *testing.T) {
	if (&Fetcher{Headless: true}).HeadlessAvailable() != true {
		t.Error("forced headless must report available")
	}
	if (&Fetcher{ChromeBin: "/nonexistent"}).HeadlessAvailable() != true {
		t.Error("an explicit binary counts as available even before first use")
	}
}
