// Package server is the HTTP surface: one page or a whole crawl in, Markdown
// or entities out, and a small UI on top of the same API it exposes — so
// what the operator clicks and what a script calls are the same thing and
// cannot drift apart.
//
// Routes:
//
//	GET  /                        the UI (no url param on /get lands here too)
//	GET  /get?url=…               Markdown of one page; add ?what=… for entities as JSON
//	POST /crawl                   start a crawl {url, mode, what, max_pages, max_next, until_date}
//	GET  /extractions             the list, newest first, without heavy bodies
//	GET  /extractions/{id}        one extraction with bodies
//	DELETE /extractions/{id}      remove it
//	POST /extractions/{id}/refresh  re-run it (pages synchronously, crawls in background)
//	GET  /healthz                 version and counts
package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/w87x/wextract/internal/crawl"
	"github.com/w87x/wextract/internal/fetch"
	"github.com/w87x/wextract/internal/llm"
	"github.com/w87x/wextract/internal/render"
	"github.com/w87x/wextract/internal/store"
)

//go:embed static
var static embed.FS

// Version is reported by /healthz; main sets it at build time.
var Version = "dev"

// Server wires the pieces together. Every dependency is injected, so tests
// bring their own stubs and nothing here dials out on its own.
type Server struct {
	Store   *store.Store
	Fetcher *fetch.Fetcher
	LLM     *llm.Client // nil means the entities tier is off
}

// New builds a server. A nil LLM is a valid, honest configuration.
func New(st *store.Store, f *fetch.Fetcher, c *llm.Client) *Server {
	return &Server{Store: st, Fetcher: f, LLM: c}
}

// Routes returns the full handler. Go 1.22 method patterns give the
// REST shape; the UI and health are plain gets.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleUI)
	mux.HandleFunc("GET /get", s.handleGet)
	mux.HandleFunc("POST /crawl", s.handleCrawl)
	mux.HandleFunc("GET /extractions", s.handleList)
	mux.HandleFunc("GET /extractions/{id}", s.handleOne)
	mux.HandleFunc("DELETE /extractions/{id}", s.handleDelete)
	mux.HandleFunc("POST /extractions/{id}/refresh", s.handleRefresh)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	return logRequests(mux)
}

// ── handlers ──

// handleUI serves the embedded page at the root.
func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := static.ReadFile("static/index.html")
	if err != nil {
		http.Error(w, "ui is missing from the build", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

// handleGet is the brief mode: one URL in, Markdown out — or, when a what
// instruction is given, entities out as JSON. The result is stored either
// way, because "what did this URL give me last week" is half the point of
// keeping history.
func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawURL == "" {
		// no url means a human typed the endpoint — show the controls, not an error
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	what := strings.TrimSpace(r.URL.Query().Get("what"))

	res, err := s.Fetcher.Fetch(r.Context(), rawURL)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	page := render.Page(res.HTML, res.FinalURL)

	var entities []map[string]any
	var entitiesRaw string
	if what != "" {
		if s.LLM == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("entity extraction is not configured — set WEXTRACT_LLM_URL and WEXTRACT_LLM_MODEL"))
			return
		}
		entities, err = s.LLM.Extract(r.Context(), what, page.MD)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		ej, _ := json.Marshal(entities)
		entitiesRaw = string(ej)
	}

	id, err := s.Store.InsertPage(r.Context(), store.Extraction{
		URL: res.FinalURL, Title: page.Title, MD: page.MD,
		Entities: entitiesRaw, Method: res.Method, Spec: what,
	})
	if err != nil {
		log.Printf("storing page: %v", err) // the fetch worked; history is the optional part
	}

	if what == "" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("X-Extraction-Id", strconv.FormatInt(id, 10))
		io.WriteString(w, page.MD)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "url": res.FinalURL, "title": page.Title, "method": res.Method,
		"md": page.MD, "entities": entities,
	})
}

// handleCrawl starts the full mode. The walk itself runs in the
// background — crawls take minutes and an HTTP request should not hold a
// worker for that — and the row tracks progress for the UI to poll.
func (s *Server) handleCrawl(w http.ResponseWriter, r *http.Request) {
	var spec crawl.Spec
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&spec); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("the body must be a crawl spec JSON: %w", err))
		return
	}
	spec.StartURL = strings.TrimSpace(spec.StartURL)
	if spec.StartURL == "" {
		writeErr(w, http.StatusBadRequest, errors.New("the spec needs a url"))
		return
	}
	if spec.Mode == "" {
		spec.Mode = "md"
	}
	if spec.Mode != "md" && spec.Mode != "entities" {
		writeErr(w, http.StatusBadRequest, errors.New("mode must be md or entities"))
		return
	}
	if spec.Mode == "entities" {
		if strings.TrimSpace(spec.What) == "" {
			writeErr(w, http.StatusBadRequest, errors.New("entities mode needs a what instruction"))
			return
		}
		if s.LLM == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("entity extraction is not configured — set WEXTRACT_LLM_URL and WEXTRACT_LLM_MODEL"))
			return
		}
	}
	specJSON, _ := json.Marshal(spec)
	id, err := s.Store.StartCrawl(r.Context(), spec.StartURL, string(specJSON))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	go s.runCrawl(id, spec)
	writeJSON(w, http.StatusAccepted, map[string]any{"id": id})
}

// runCrawl is the background walk. The context is fresh — not the request
// one — because the work outlives the request that asked for it; a hard
// timeout keeps a runaway site from pinning a goroutine forever.
func (s *Server) runCrawl(id int64, spec crawl.Spec) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	c := &crawl.Crawler{Fetcher: s.Fetcher, LLM: s.LLM}
	res, err := c.Run(ctx, spec)
	if err != nil {
		pages := 0
		if res != nil {
			pages = len(res.Pages)
		}
		if serr := s.Store.FinishCrawl(ctx, id, "failed", "", "", "", "", pages, nil, err.Error()); serr != nil {
			log.Printf("crawl %d: recording failure: %v", id, serr)
		}
		log.Printf("crawl %d failed: %v", id, err)
		return
	}
	title, method := "", ""
	if len(res.Pages) > 0 {
		title = res.Pages[0].Title
	}
	if len(res.Methods) > 0 {
		method = strings.Join(res.Methods, "+")
	}
	var entitiesRaw string
	if len(res.Entities) > 0 {
		ej, _ := json.Marshal(res.Entities)
		entitiesRaw = string(ej)
	}
	if serr := s.Store.FinishCrawl(ctx, id, "done", title, res.MD, method, res.Stopped, len(res.Pages), json.RawMessage(entitiesRaw), ""); serr != nil {
		log.Printf("crawl %d: recording result: %v", id, serr)
	}
}

// handleList feeds the UI table: rows without their heavy bodies.
func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Store.List(r.Context(), 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// handleOne returns a full row — the detail view behind a list click.
func (s *Server) handleOne(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	e, found, err := s.Store.Get(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, fmt.Errorf("extraction %d does not exist", id))
		return
	}
	writeJSON(w, http.StatusOK, e)
}

// handleDelete removes a row.
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.Store.Delete(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRefresh re-runs an extraction. A page refreshes synchronously —
// one fetch, one render, the same id updated in place. A crawl replays its
// stored spec in the background, exactly as the first run did, so mode,
// instruction and constraints survive the refresh.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	e, found, err := s.Store.Get(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, fmt.Errorf("extraction %d does not exist", id))
		return
	}

	if e.Kind == "page" {
		res, err := s.Fetcher.Fetch(r.Context(), e.URL)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		page := render.Page(res.HTML, res.FinalURL)
		e.URL, e.Title, e.MD, e.Method, e.Status = res.FinalURL, page.Title, page.MD, res.Method, "done"
		// a stored entities payload is re-extracted with the stored instruction; without one it is kept as is
		if e.Entities != "" && e.Spec != "" && s.LLM != nil {
			entities, xerr := s.LLM.Extract(r.Context(), e.Spec, page.MD)
			if xerr != nil {
				writeErr(w, http.StatusBadGateway, xerr)
				return
			}
			ej, _ := json.Marshal(entities)
			e.Entities = string(ej)
		}
		if uerr := s.Store.Update(r.Context(), id, e); uerr != nil {
			writeErr(w, http.StatusInternalServerError, uerr)
			return
		}
		updated, _, _ := s.Store.Get(r.Context(), id)
		writeJSON(w, http.StatusOK, updated)
		return
	}

	// crawl: replay the stored spec, or fall back to a plain md walk when the row predates specs
	var spec crawl.Spec
	if e.Spec != "" {
		_ = json.Unmarshal([]byte(e.Spec), &spec)
	}
	if spec.StartURL == "" {
		spec.StartURL = e.URL
		spec.Mode = "md"
	}
	if err := s.Store.MarkRunning(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	go s.runCrawl(id, spec)
	writeJSON(w, http.StatusAccepted, map[string]any{"id": id, "status": "running"})
}

// handleHealth is the deploy probe: the store answers, the service is up.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	pages, crawls, running, err := s.Store.Sum(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "version": Version,
		"pages": pages, "crawls": crawls, "running": running,
	})
}

// ── plumbing ──

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("the id in the path must be a positive number"))
		return 0, false
	}
	return id, true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// logRequests is the one line of observability a personal service needs:
// method, path, status, duration — to stderr, where docker logs it.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/healthz" { // probes would drown the log
			return
		}
		log.Printf("%s %s %d %s", r.Method, r.URL.RequestURI(), rec.code, time.Since(start).Round(time.Millisecond))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}
