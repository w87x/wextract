package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExtractRoundTrip(t *testing.T) {
	var gotInstruction, gotPage string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) != 2 {
			t.Fatalf("messages = %d", len(body.Messages))
		}
		gotInstruction = body.Messages[1].Content
		gotPage = body.Messages[1].Content
		w.Write([]byte(`{"choices":[{"message":{"content":"[{\"title\":\"A\",\"code\":\"x1\"},{\"title\":\"B\",\"code\":\"x2\"}]"}}]}`))
	}))
	defer srv.Close()

	c := New(Config{URL: srv.URL + "/v1", Model: "m1"})
	if c == nil {
		t.Fatal("configured client came back nil")
	}
	ents, err := c.Extract(context.Background(), "all book titles and their codes", "page text here")
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 2 || ents[0]["title"] != "A" || ents[1]["code"] != "x2" {
		t.Errorf("entities = %#v", ents)
	}
	if !strings.Contains(gotInstruction, "all book titles and their codes") {
		t.Errorf("instruction not sent: %q", gotInstruction)
	}
	if !strings.Contains(gotPage, "page text here") {
		t.Errorf("page text not sent")
	}
}

func TestNewNilWhenUnconfigured(t *testing.T) {
	if New(Config{}) != nil {
		t.Error("empty config must yield a nil client — callers treat nil as the tier being off")
	}
	var c *Client
	if _, err := c.Extract(context.Background(), "x", "y"); err == nil {
		t.Error("nil client must error, not panic")
	}
}

func TestParseEntitiesTolerance(t *testing.T) {
	cases := []struct {
		name, in string
		want     int
	}{
		{"plain array", `[{"a":1},{"a":2}]`, 2},
		{"fenced", "```json\n[{\"a\":1}]\n```", 1},
		{"prose around", `Sure! Here you go: [{"a":1}] hope that helps`, 1},
		{"wrapped in object", `{"entities": [{"a":1},{"a":2},{"a":3}]}`, 3},
	}
	for _, c := range cases {
		ents, err := ParseEntities(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if len(ents) != c.want {
			t.Errorf("%s: got %d entities, want %d", c.name, len(ents), c.want)
		}
	}
	for _, bad := range []string{"", "no json here at all", "[unterminated"} {
		if _, err := ParseEntities(bad); err == nil {
			t.Errorf("ParseEntities(%q) should fail", bad)
		}
	}
}

func TestExtractEndpointError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"boom"}`))
	}))
	defer srv.Close()
	c := New(Config{URL: srv.URL + "/v1", Model: "m"})
	if _, err := c.Extract(context.Background(), "x", "y"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("error = %v, want the endpoint body in it", err)
	}
}
