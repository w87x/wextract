// Package fetch implements the escalation ladder that turns a URL into
// rendered HTML. Tier one is a plain HTTP client — fast, cheap, and
// enough for most pages. Pages that answer with a bot challenge or a
// JavaScript shell escalate: a headless Chromium renders JS shells
// (chromedp, in-process API, browser binary required), and a configured
// FlareSolverr upstream solves challenges that a bare browser cannot
// pass. Each result records which tier answered, because "did it need
// magic" is a fact worth showing in the UI.
package fetch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/w87x/wextract/internal/render"
)

// Tiers, in escalation order.
const (
	TierHTTP     = "http"
	TierHeadless = "headless"
	TierFlare    = "flaresolverr"
)

// Result is one fetched page.
type Result struct {
	HTML     []byte
	FinalURL string
	Method   string // which tier answered
}

// Fetcher is the ladder. Every field is optional except the plain
// client, which defaults to a proxy-aware one.
type Fetcher struct {
	// Client is tier one. Nil means a default client that honors
	// http_proxy/https_proxy — table stakes behind corporate proxies.
	Client *http.Client
	// ChromeBin names the Chromium binary for the headless tier; empty
	// means auto-detect, and none found means the tier is off.
	ChromeBin string
	// FlareSolverr is the base URL of a FlareSolverr instance (for
	// example http://localhost:8191). Empty disables the tier.
	FlareSolverr string
	// Headless enables the headless tier explicitly (tests use this to
	// force the ladder shape).
	Headless bool
	// DisableHeadless forces the headless tier off, even when a browser
	// exists on the machine. CI runners ship Chrome, and without this
	// switch tests would depend on the host: a js-shell fixture would
	// escalate to a real browser launch and the run would be neither
	// fast nor deterministic.
	DisableHeadless bool
}

// Fetch pulls a URL through the ladder. ctx bounds the whole climb, not
// one tier; a page allowed ten seconds gets ten seconds total.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (*Result, error) {
	res, err := f.fetchHTTP(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	challenge := render.LooksLikeChallenge(res.HTML)
	if !challenge && !f.jsShell(res.HTML) && res.Method == TierHTTP {
		return res, nil
	}

	// Challenges go to FlareSolverr first when it exists — it exists to
	// solve them. JS shells go to the headless tier, which is cheaper.
	if challenge && f.FlareSolverr != "" {
		if fr, err := f.fetchFlare(ctx, rawURL); err == nil {
			return fr, nil
		}
	}
	if chrome := f.chromePath(); chrome != "" {
		if hr, err := f.fetchHeadless(ctx, chrome, res.FinalURL); err == nil {
			return hr, nil
		}
	}
	if !challenge && f.FlareSolverr != "" {
		if fr, err := f.fetchFlare(ctx, rawURL); err == nil {
			return fr, nil
		}
	}
	if challenge {
		return nil, fmt.Errorf("%s serves a bot challenge that neither headless Chromium (not installed) nor FlareSolverr (not configured) could pass", rawURL)
	}
	return res, nil // a JS shell with no better tier still returns what plain HTTP got
}

// HeadlessAvailable reports whether the headless tier can run — a
// browser binary exists or the tier was forced on. The crawler asks
// before budgeting script-pagination presses.
func (f *Fetcher) HeadlessAvailable() bool {
	return f.chromePath() != ""
}

// fetchHTTP is tier one.
func (f *Fetcher) fetchHTTP(ctx context.Context, rawURL string) (*Result, error) {
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en,ru;q=0.8")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	return &Result{HTML: body, FinalURL: resp.Request.URL.String(), Method: TierHTTP}, nil
}

// jsShell reports whether a page is markup without content: text near
// zero, scripts present. Modern SPAs ship exactly this to a plain
// client, and rendering them is what the headless tier is for.
func (f *Fetcher) jsShell(body []byte) bool {
	if len(body) < 200 {
		return true
	}
	text := render.Text(body)
	return len(text) < 400 && bytes.Contains(body, []byte("<script"))
}

// chromePath finds a Chromium binary: explicit override first, then the
// usual locations on Linux servers, containers and macOS dev machines.
// Empty means the headless tier is unavailable — an honest absence, not
// an error.
func (f *Fetcher) chromePath() string {
	if f.DisableHeadless {
		return ""
	}
	if f.ChromeBin != "" {
		return f.ChromeBin
	}
	if f.Headless {
		// forced on: let chromedp do its own discovery
		return "chromedp-default"
	}
	for _, p := range []string{
		"/usr/bin/chromium", "/usr/bin/chromium-browser", "/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable", "/snap/bin/chromium",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// fetchHeadless is tier two: real Chromium, real DOM, the page as a
// browser sees it. The wait is a compromise: network idle plus a beat,
// because infinite-scroll pages never truly settle and a fixed beat is
// deterministic — the same page always yields the same render.
func (f *Fetcher) fetchHeadless(ctx context.Context, chromeBin, rawURL string) (*Result, error) {
	opts := append(chromedp.DefaultExecAllocatorOptions[:2],
		chromedp.Flag("headless", true),
		chromedp.Flag("no-sandbox", true), // containers run as root; scraping does not need a sandboxed browser
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true), // docker /dev/shm is 64 MB by default
		chromedp.Flag("hide-scrollbars", true),
	)
	if chromeBin != "chromedp-default" {
		opts = append(opts, chromedp.ExecPath(chromeBin))
	}
	allocCtx, cancel := chromedp.NewExecAllocator(ctx, opts...)
	defer cancel()
	browserCtx, cancel2 := chromedp.NewContext(allocCtx)
	defer cancel2()

	if err := chromedp.Do(browserCtx,
		chromedp.Navigate(rawURL),
		chromedp.WaitReady("body"),
		chromedp.Sleep(1500*time.Millisecond),
	); err != nil {
		return nil, fmt.Errorf("headless render of %s: %w", rawURL, err)
	}
	out, err := chromedp.Run(browserCtx, chromedp.OuterHTML("html"))
	if err != nil {
		return nil, fmt.Errorf("headless render of %s: %w", rawURL, err)
	}
	finalURL := rawURL
	if loc, lerr := chromedp.Run(browserCtx, chromedp.Location()); lerr == nil && loc != "" {
		finalURL = loc
	}
	if render.LooksLikeChallenge([]byte(out)) {
		return nil, fmt.Errorf("headless render of %s still hit a challenge", rawURL)
	}
	return &Result{HTML: []byte(out), FinalURL: finalURL, Method: TierHeadless}, nil
}

// fetchFlare is tier three: hand the URL to FlareSolverr, which runs
// its own patched browser farm to pass challenges, and take back the
// solved HTML.
func (f *Fetcher) fetchFlare(ctx context.Context, rawURL string) (*Result, error) {
	payload, err := json.Marshal(map[string]any{
		"cmd":        "request.get",
		"url":        rawURL,
		"maxTimeout": 60000,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(f.FlareSolverr, "/")+"/v1", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 90 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("flaresolverr: %w", err)
	}
	defer resp.Body.Close()
	var fr struct {
		Status   string `json:"status"`
		Message  string `json:"message"`
		Solution struct {
			URL  string `json:"url"`
			HTML string `json:"response"`
		} `json:"solution"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&fr); err != nil {
		return nil, fmt.Errorf("flaresolverr: %w", err)
	}
	if fr.Status != "ok" || fr.Solution.HTML == "" {
		return nil, fmt.Errorf("flaresolverr: %s", fr.Message)
	}
	return &Result{HTML: []byte(fr.Solution.HTML), FinalURL: fr.Solution.URL, Method: TierFlare}, nil
}
