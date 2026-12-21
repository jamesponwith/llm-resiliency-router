package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Component test: OpenAI-compatible providers receive client headers intact,
// including the User-Agent and x-opencode-session headers OpenCode Go uses.
func TestPassthroughPreservesHeaders(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Echo-User-Agent", r.Header.Get("User-Agent"))
		w.Header().Set("Echo-X-Opencode-Session", r.Header.Get("X-Opencode-Session"))
		io.WriteString(w, `{"object":"chat.completion"}`)
	}))
	defer fake.Close()

	cfg := &Config{Upstreams: []Upstream{{Name: "fake", URL: fake.URL}}, Health: testHealth()}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	req, err := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "opencode-go/1.0")
	req.Header.Set("X-Opencode-Session", "sess-abc-123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Echo-User-Agent"); got != "opencode-go/1.0" {
		t.Errorf("User-Agent = %q, want opencode-go/1.0", got)
	}
	if got := resp.Header.Get("Echo-X-Opencode-Session"); got != "sess-abc-123" {
		t.Errorf("X-Opencode-Session = %q, want sess-abc-123", got)
	}
}

// Component test: the per-upstream Models map rewrites the requested model
// before forwarding, so a client asking for gpt-4o can be routed to a local
// Ollama model like llama3.2 on failover.
func TestPassthroughModelMapping(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Echo-Body", string(body))
		io.WriteString(w, `{"object":"chat.completion"}`)
	}))
	defer fake.Close()

	cfg := &Config{
		Upstreams: []Upstream{{
			Name:   "fake",
			URL:    fake.URL,
			Models: map[string]string{"gpt-4o": "llama3.2"},
		}},
		Health: testHealth(),
	}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-4o"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	var echoed struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(resp.Header.Get("Echo-Body")), &echoed); err != nil {
		t.Fatalf("decoding echoed body: %v", err)
	}
	if echoed.Model != "llama3.2" {
		t.Errorf("upstream model = %q, want llama3.2", echoed.Model)
	}
}
