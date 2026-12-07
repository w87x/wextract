// wextract: URL in, Markdown or entities out.
//
// The binary is deliberately thin: flags and environment (WEXTRACT_*)
// name the knobs, everything else lives in internal packages. It runs as
// one process — store, fetch ladder, optional LLM tier, HTTP — because
// the deploy target is one container on a machine that matters to one
// operator.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/w87x/wextract/internal/fetch"
	"github.com/w87x/wextract/internal/llm"
	"github.com/w87x/wextract/internal/server"
	"github.com/w87x/wextract/internal/store"
)

// Version is set at build time by the release pipeline (-ldflags).
var Version = "dev"

// env reads a setting: the flag value wins, then the environment, then the
// default — so a container can be configured entirely by env and a shell
// session can still override per run.
func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	addr := flag.String("addr", env("WEXTRACT_ADDR", ":8080"), "listen address")
	dbPath := flag.String("db", env("WEXTRACT_DB", "wextract.db"), "SQLite database path")
	chrome := flag.String("chrome", env("WEXTRACT_CHROME", ""), "Chromium binary for the headless tier (empty: auto-detect)")
	flare := flag.String("flaresolverr", env("WEXTRACT_FLARE", ""), "FlareSolverr base URL for challenge pages (empty: off)")
	llmURL := flag.String("llm-url", env("WEXTRACT_LLM_URL", ""), "OpenAI-compatible chat endpoint for entities (empty: off)")
	llmModel := flag.String("llm-model", env("WEXTRACT_LLM_MODEL", ""), "model name at that endpoint")
	llmKey := flag.String("llm-key", env("WEXTRACT_LLM_KEY", ""), "bearer token for that endpoint")
	showVer := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVer {
		log.Printf("wextract %s", Version)
		return
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("opening %s: %v", *dbPath, err)
	}
	defer st.Close()

	fetcher := &fetch.Fetcher{
		ChromeBin:    *chrome,
		FlareSolverr: *flare,
	}
	var client *llm.Client
	if *llmURL != "" {
		client = llm.New(llm.Config{URL: *llmURL, Model: *llmModel, Key: *llmKey})
		if *llmModel == "" {
			log.Printf("WEXTRACT_LLM_URL is set without WEXTRACT_LLM_MODEL — the endpoint will likely reject the request")
		}
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           server.New(st, fetcher, client).Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	server.Version = Version

	go func() {
		log.Printf("wextract %s listening on %s (db %s, chrome %s, llm %s)", Version, *addr, *dbPath, onOff(*chrome, fetcher.HeadlessAvailable()), onOff(*llmURL, client != nil))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serving: %v", err)
		}
	}()

	// graceful stop: in-flight crawls keep their store writes, the WAL
	// checkpoint happens on close, docker gives the process its timeout.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	log.Printf("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
}

func onOff(explicit string, available bool) string {
	if explicit != "" {
		if !available {
			return explicit + " (not found)"
		}
		return explicit
	}
	if available {
		return "auto-detected"
	}
	return "off"
}
