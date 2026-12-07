// Package llm is the entity-extraction engine hook: an OpenAI-compatible
// chat endpoint, configurable by URL, model and key. Local servers
// (ollama, llama.cpp, vLLM) speak the same shape, so "local llm for
// captchas" and "extract entities" share one plumbing when that day
// comes. The prompt discipline is strict — JSON array out, no prose —
// and the parser tolerates the code fences models love to add anyway.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Client talks to one chat endpoint.
type Client struct {
	URL   string // base URL, e.g. http://localhost:11434/v1 — the /chat/completions suffix is appended
	Model string
	Key   string // optional bearer token
	HTTP  *http.Client
}

// Config is what the operator sets; empty URL means the tier is off.
type Config struct {
	URL   string
	Model string
	Key   string
	HTTP  *http.Client // optional override, tests point it at a stub
}

// New returns nil when unconfigured — callers treat nil as "entities
// unavailable" and say so honestly rather than erroring mid-request.
func New(cfg Config) *Client {
	if cfg.URL == "" {
		return nil
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 120 * time.Second}
	}
	return &Client{URL: cfg.URL, Model: cfg.Model, Key: cfg.Key, HTTP: cfg.HTTP}
}

// maxContextChars bounds the page text sent to the model. Local models
// have small contexts and remote ones bill by the token; the head of
// the page carries the entities in practice, and truncation is stated
// in the prompt so the model does not hallucinate completeness.
const maxContextChars = 24000

// Extract asks the model to pull structured entities out of page text
// per a natural-language instruction ("all book titles and their
// codes"). The answer is a JSON array of objects; the objects themselves
// are model-decided, because predefining schemas per site is exactly
// the boilerplate this tool exists to avoid.
func (c *Client) Extract(ctx context.Context, instruction, pageText string) ([]map[string]any, error) {
	if c == nil {
		return nil, fmt.Errorf("entity extraction needs an LLM endpoint — set WEXTRACT_LLM_URL and WEXTRACT_LLM_MODEL")
	}
	if len(pageText) > maxContextChars {
		pageText = pageText[:maxContextChars]
	}
	sys := "You extract structured data from web pages. You answer with a JSON array of objects and nothing else — no prose, no explanation, no code fences. If nothing matches, answer with an empty array."
	usr := fmt.Sprintf("From the page text below, extract: %s\n\nEach object must carry the fields the instruction names. Return only the JSON array.\n\nPage text:\n%s", instruction, pageText)

	body, err := json.Marshal(map[string]any{
		"model": c.Model,
		"messages": []map[string]string{
			{"role": "system", "content": sys},
			{"role": "user", "content": usr},
		},
		"temperature": 0,
	})
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimSuffix(c.URL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("llm endpoint: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("llm endpoint: status %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var cr struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&cr); err != nil {
		return nil, fmt.Errorf("parsing llm response: %w", err)
	}
	if len(cr.Choices) == 0 {
		return nil, fmt.Errorf("llm endpoint returned no choices")
	}
	return ParseEntities(cr.Choices[0].Message.Content)
}

var fenceRe = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)```")

// ParseEntities pulls the JSON array out of a model answer, tolerating
// code fences and stray prose around it. A model that answers with an
// object wrapping the array gets the array unwrapped.
func ParseEntities(content string) ([]map[string]any, error) {
	content = strings.TrimSpace(content)
	if m := fenceRe.FindStringSubmatch(content); m != nil {
		content = strings.TrimSpace(m[1])
	}
	// find the outermost JSON value in the answer
	start := strings.Index(content, "[")
	objStart := strings.Index(content, "{")
	if start < 0 || (objStart >= 0 && objStart < start) {
		if objStart >= 0 {
			var wrapped struct {
				Entities []map[string]any `json:"entities"`
				Items    []map[string]any `json:"items"`
				Data     []map[string]any `json:"data"`
			}
			if err := json.Unmarshal([]byte(content[objStart:]), &wrapped); err == nil {
				for _, cand := range [][]map[string]any{wrapped.Entities, wrapped.Items, wrapped.Data} {
					if cand != nil {
						return cand, nil
					}
				}
			}
		}
		return nil, fmt.Errorf("the model answer carries no JSON array: %.120s", content)
	}
	end := strings.LastIndex(content, "]")
	if end < start {
		return nil, fmt.Errorf("the model answer has an unterminated JSON array: %.120s", content)
	}
	var out []map[string]any
	if err := json.Unmarshal([]byte(content[start:end+1]), &out); err != nil {
		return nil, fmt.Errorf("parsing the model JSON: %w", err)
	}
	return out, nil
}
