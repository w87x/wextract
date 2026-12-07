package fetch

import (
	"context"
	"fmt"
	"time"

	"github.com/chromedp/chromedp"
)

// clickNextJS is the in-page script that finds and presses a next-page
// control. It mirrors the link-side heuristics in the crawl package —
// rel=next first, then controls whose text or aria-label says next in
// the languages that dominate the web — because a site that says
// "next" in its anchor says it in its button too. The script runs
// synchronously and reports whether anything was pressed, so the
// driver loop knows when the pagination ran out.
const clickNextJS = `(function() {
	const texts = ["next", "next page", "older", ">", "→", "->", "»",
		"следующая", "далее", "вперёд", "вперед"];
	const norm = s => (s || "").trim().toLowerCase();
	const isNextText = s => texts.includes(norm(s));
	const visible = el => {
		const r = el.getBoundingClientRect();
		return r.width > 0 && r.height > 0;
	};
	// priority 1: the semantic attribute
	let cands = Array.from(document.querySelectorAll('[rel="next"]'));
	// priority 2: explicit labels
	if (!cands.length) {
		cands = Array.from(document.querySelectorAll('a, button, [role="button"]')).filter(el =>
			isNextText(el.getAttribute("aria-label")) || isNextText(el.title));
	}
	// priority 3: visible text
	if (!cands.length) {
		cands = Array.from(document.querySelectorAll('a, button, [role="button"]')).filter(el =>
			visible(el) && isNextText(el.innerText));
	}
	for (const el of cands) {
		if (!visible(el)) continue;
		el.click();
		return true;
	}
	return false;
})()`

// ClickNext drives script pagination: it loads rawURL in headless
// Chromium, harvests the DOM, presses a next control, waits for the
// mutation to land, and repeats — handing every DOM snapshot to onPage.
// The first harvest is the starting page itself, so the caller sees it
// and can dedupe it against already-visited content.
//
// It returns how many presses landed and a human phrase for why the
// pressing stopped. With no browser available it returns zero presses
// and says so — script pagination is simply not on the menu.
func (f *Fetcher) ClickNext(ctx context.Context, rawURL string, maxPresses int, onPage func(html []byte, finalURL string)) (presses int, stopped string) {
	chrome := f.chromePath()
	if chrome == "" {
		return 0, "no Chromium binary is available for script pagination"
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:2],
		chromedp.Flag("headless", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("hide-scrollbars", true),
	)
	if chrome != "chromedp-default" {
		opts = append(opts, chromedp.ExecPath(chrome))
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
		return 0, fmt.Sprintf("opening %s for script pagination failed: %v", rawURL, err)
	}

	for presses < maxPresses {
		if ctx.Err() != nil {
			return presses, "cancelled"
		}
		out, err := chromedp.Run(browserCtx, chromedp.OuterHTML("html"))
		if err != nil {
			return presses, fmt.Sprintf("harvesting the page failed: %v", err)
		}
		loc, lerr := chromedp.Run(browserCtx, chromedp.Location())
		if lerr != nil || loc == "" {
			loc = rawURL
		}
		onPage([]byte(out), loc)

		pressed, err := chromedp.Run(browserCtx, chromedp.Evaluate[bool](clickNextJS))
		if err != nil {
			return presses, fmt.Sprintf("pressing next failed: %v", err)
		}
		if !pressed {
			return presses, "no next control remained on the page"
		}
		presses++
		// the wait for the mutation: a fixed beat, deterministic, the
		// same compromise the single-page render makes
		if err := chromedp.Do(browserCtx, chromedp.Sleep(1500*time.Millisecond)); err != nil {
			return presses, fmt.Sprintf("waiting for the next page failed: %v", err)
		}
	}
	// the loop ended on the press budget; harvest the last state too
	if out, err := chromedp.Run(browserCtx, chromedp.OuterHTML("html")); err == nil {
		loc, lerr := chromedp.Run(browserCtx, chromedp.Location())
		if lerr != nil || loc == "" {
			loc = rawURL
		}
		onPage([]byte(out), loc)
	}
	return presses, fmt.Sprintf("reached the next-press cap (%d)", maxPresses)
}
