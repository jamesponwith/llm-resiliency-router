package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOAuthRefreshAttachesBearerAndSkipsUnmappedUpstream(t *testing.T) {
	var sawAuth, sawRefresh string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "refresh-secret") {
			t.Errorf("refresh token was forwarded upstream")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"ok","choices":[{"message":{"content":"GROK_ROUTER_OK"}}]}`)
	}))
	defer upstream.Close()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		vals, _ := url.ParseQuery(string(b))
		sawRefresh = vals.Get("refresh_token")
		if vals.Get("grant_type") != "refresh_token" || vals.Get("client_id") != "test-client" {
			t.Errorf("refresh form = %s", b)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"access_token":"fresh-access","refresh_token":"refresh-secret","expires_in":3600}`)
	}))
	defer tokenSrv.Close()

	store := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(store, []byte(`{"xai":{"type":"oauth","access":"expired-access","refresh":"refresh-secret","expires":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unmapped upstream was called for grok-4.7")
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	cfg := &Config{
		Mode: "action",
		Upstreams: []Upstream{
			{Name: "opencode-go", URL: other.URL, Models: map[string]string{"kimi-k2.7-code": "kimi-k2.7-code"}},
			{Name: "xai", URL: upstream.URL, Models: map[string]string{"grok-4.7": "grok-4.7"}, OAuth: &OAuth{
				Provider: "xai", Store: store, ClientID: "test-client", TokenURL: tokenSrv.URL,
			}},
		},
		Health: testHealth(),
	}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"grok-4.7"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, b)
	}
	if sawAuth != "Bearer fresh-access" {
		t.Errorf("authorization = %q, want refreshed bearer", sawAuth)
	}
	if sawRefresh != "refresh-secret" {
		t.Errorf("token server did not receive the refresh token")
	}
	b, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "fresh-access") || strings.Contains(string(b), "expired-access") {
		t.Errorf("oauth store was not updated with the refreshed access token")
	}
	var parsed map[string]map[string]any
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["xai"]["refresh"] != "refresh-secret" {
		t.Errorf("refresh token was not preserved")
	}
}

// A refresh that succeeds but cannot be persisted must still be used: xAI may
// have rotated the refresh token, and discarding it locks out OpenCode too.
func TestOAuthRefreshSurvivesUnwritableStore(t *testing.T) {
	refreshes := 0
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes++
		io.WriteString(w, `{"access_token":"fresh-access","refresh_token":"rotated","expires_in":3600}`)
	}))
	defer tokenSrv.Close()
	dir := t.TempDir()
	store := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(store, []byte(`{"xai":{"type":"oauth","access":"","refresh":"r1","expires":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil { // temp file + rename now fail
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)

	cfg := OAuth{Provider: "xai", Store: store, ClientID: "c", TokenURL: tokenSrv.URL}
	for i := 0; i < 2; i++ {
		tok, err := xaiAccessToken(cfg)
		if err != nil || tok != "fresh-access" {
			t.Fatalf("call %d: token = %q, err = %v; want the refreshed token", i, tok, err)
		}
	}
	if refreshes != 1 {
		t.Errorf("refreshed %d times, want 1 (the new token must be cached)", refreshes)
	}
}
