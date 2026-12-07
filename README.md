# wextract

URL in, Markdown or entities out — a small self-hosted web extraction
service. Give it a page and it hands back clean Markdown with links; ask
it a question about the page (`all book titles and their codes`) and it
hands back JSON. Point it at a paginated listing and it walks the
pagination — `?p=2` links or pure-JS next buttons — under hard caps you
set.

It is one Go binary plus an embedded UI, backed by SQLite. Every
extraction is stored: review it, refresh it, delete it from the same page
you used to start it.

```
docker run -p 8080:8080 -v wextract-data:/data ghcr.io/w87x/wextract:latest
```

Then open http://localhost:8080 — or call the same API the UI calls.

## The escalation ladder

Not every page answers a plain HTTP client, so fetching climbs a ladder
and records which tier answered:

1. **http** — a plain client with honest browser headers. Most pages.
2. **headless** — real Chromium (chromedp) for JavaScript shells and
   JS-driven pagination. Ships inside the container.
3. **flaresolverr** — for bot challenges a bare browser cannot pass.
   Optional sidecar, see `docker-compose.yml`.

The entities tier is any OpenAI-compatible chat endpoint — ollama,
llama.cpp, vLLM or a hosted one. Unset means off, and the service says
so honestly instead of failing mid-request.

## API

Brief mode — one URL, Markdown out:

```
GET /get?url=https://example.com/page
```

Entities — add a plain-language instruction, get JSON:

```
GET /get?url=…&what=all book titles and their codes
```

Full mode — a crawl under constraints. The walk follows `rel=next`
anchors, next-word links and `+1` page params; `max_next` covers
pagination that only exists as a JS button.

```
POST /crawl
{
  "url": "https://example.com/books?p=1",
  "mode": "entities",          // or "md"
  "what": "all book titles and their codes",
  "max_pages": 10,             // page-count cap (default 10, hard cap 200)
  "max_next": 0,                // scripted next-presses (cap 100)
  "until_date": "2025-01-01"   // stop when entities get older
}
→ 202 {"id": 7}
```

History:

```
GET    /extractions            list, newest first
GET    /extractions/7          one, with bodies
DELETE /extractions/7          remove
POST   /extractions/7/refresh  re-run it (crawls replay their stored spec)
GET    /healthz                version and counts
```

## Configuration

Flags and environment, flags win:

| env | flag | default | what |
|---|---|---|---|
| `WEXTRACT_ADDR` | `-addr` | `:8080` | listen address |
| `WEXTRACT_DB` | `-db` | `wextract.db` | SQLite path (in the container: `/data/wextract.db`) |
| `WEXTRACT_CHROME` | `-chrome` | auto-detect | Chromium binary for the headless tier |
| `WEXTRACT_FLARE` | `-flaresolverr` | off | FlareSolverr base URL |
| `WEXTRACT_LLM_URL` | `-llm-url` | off | OpenAI-compatible endpoint for entities |
| `WEXTRACT_LLM_MODEL` | `-llm-model` | — | model name at that endpoint |
| `WEXTRACT_LLM_KEY` | `-llm-key` | — | bearer token for that endpoint |

## Deploy

`docker-compose.yml` runs wextract with a FlareSolverr sidecar and a
`./data` volume. The image is multi-arch (`linux/amd64`, `linux/arm64`)
— it runs the same on Apple Silicon and on servers. Tags `v*` build the
image and the static binaries in CI (`.github/workflows/release.yml`).

## Use as a Go library

The extraction mechanics are importable; only the service plumbing
(store, HTTP server, LLM client) stays under `internal/`:

```go
import (
	"github.com/w87x/wextract/render" // HTML → Markdown: readability drops, GFM tables, absolute links
	"github.com/w87x/wextract/fetch"  // escalation ladder: plain HTTP → headless Chromium → FlareSolverr
	"github.com/w87x/wextract/crawl"  // pagination walker: rel=next / next-word / +1 page params, JS next presses
)
```

## Behind a corporate proxy

The fetch ladder honors `http_proxy`/`https_proxy`. If the proxy
re-signs TLS (a MITM), mount the CA bundle and point `SSL_CERT_FILE`
at it — Go reads it natively, and so does the in-container Chromium:

```
docker run -v /etc/ssl/certs/ca-certificates.crt:/etc/ssl/certs/ca-certificates.crt:ro \
  -e SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt ...
```

## Design notes

- **Pure Go, no CGO.** The SQLite driver is `modernc.org/sqlite`, so the
  build is static and one pipeline covers both architectures.
- **One table.** A single page and a fifty-page crawl are the same thing
  at different scale, so every id behaves the same when viewed,
  refreshed or deleted.
- **Crawls have brakes.** Page-count and next-press caps are enforced in
  code, not trusted from the request; a date floor stops walks past what
  you care about. Duplicate content (same rendered text) ends a walk.
- **Tests touch no network.** Fetch tiers that need a browser or
  FlareSolverr skip themselves when absent.

## License

MIT
