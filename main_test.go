package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jamesponwith/llm-resiliency-router/chaos"
)

func TestLoadConfig(t *testing.T) {
	tests := []struct {
		name       string
		yamlSrc    string
		wantErr    bool
		wantListen string
	}{
		{"default listen is loopback", "upstreams:\n  - name: x\n    url: http://localhost:1\n", false, "127.0.0.1:8484"},
		{"explicit listen", "listen: :9000\nupstreams:\n  - name: x\n    url: http://localhost:1\n", false, ":9000"},
		{"no upstreams", "listen: :9000\n", true, ""},
		{"missing scheme", "upstreams:\n  - name: x\n    url: localhost:1\n", true, ""},
		{"unknown kind", "upstreams:\n  - name: x\n    kind: bard\n", true, ""},
		{"kind implies url", "upstreams:\n  - name: x\n    kind: ollama\n", false, "127.0.0.1:8484"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(p, []byte(tt.yamlSrc), 0o644); err != nil {
				t.Fatal(err)
			}
			c, err := loadConfig(p)
			if (err != nil) != tt.wantErr {
				t.Fatalf("loadConfig() err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && c.Listen != tt.wantListen {
				t.Errorf("Listen = %q, want %q", c.Listen, tt.wantListen)
			}
		})
	}
}

// Anyone who can reach the listener spends the configured credentials, so
// binding beyond this host must be noticed.
func TestExposed(t *testing.T) {
	for listen, want := range map[string]bool{
		"127.0.0.1:8484": false,
		"localhost:8484": false,
		"[::1]:8484":     false,
		":8484":          true,
		"0.0.0.0:8484":   true,
		"[::]:8484":      true,
		"192.168.1.5:80": true,
		"router.lan:80":  true,
	} {
		if got := exposed(listen); got != want {
			t.Errorf("exposed(%q) = %v, want %v", listen, got, want)
		}
	}
}

func TestLoadConfigHealthDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	src := "upstreams:\n  - name: x\n    kind: ollama\nhealth:\n  eject_after: 5\n  probe_interval: 30s\n"
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Health.EjectAfter != 5 {
		t.Errorf("EjectAfter = %d, want explicit 5", c.Health.EjectAfter)
	}
	if time.Duration(c.Health.ProbeInterval) != 30*time.Second {
		t.Errorf("ProbeInterval = %v, want parsed 30s", time.Duration(c.Health.ProbeInterval))
	}
	if time.Duration(c.Health.Timeout) != 30*time.Second {
		t.Errorf("Timeout = %v, want 30s default", time.Duration(c.Health.Timeout))
	}
}

// The checked-in OpenCode Go example config parses and has the expected
// primary/fallback upstreams and model mappings.
func TestLoadConfigOpencodeExample(t *testing.T) {
	c, err := loadConfig("config.opencode.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode != "learn" {
		t.Errorf("mode = %q, want learn", c.Mode)
	}
	if c.Listen != "127.0.0.1:8484" {
		t.Errorf("listen = %q, want loopback-only binding", c.Listen)
	}
	if len(c.Upstreams) != 3 {
		t.Fatalf("upstreams = %d, want 3", len(c.Upstreams))
	}
	if got := c.Upstreams[0]; got.Name != "opencode-go" || got.Kind != "openai" || got.URL != "https://opencode.ai/zen/go" || got.APIKeyEnv != "OPENCODE_API_KEY" {
		t.Errorf("OpenCode Go upstream = %+v", got)
	}
	if got := c.Upstreams[1]; got.Name != "xai" || got.OAuth == nil || got.OAuth.Provider != "xai" || got.APIKeyEnv != "" {
		t.Errorf("xai upstream = %+v, want oauth-only", got)
	}
	if got := c.Upstreams[2]; got.Name != "local" || got.Kind != "ollama" {
		t.Errorf("ollama upstream = %+v", got)
	}
	for i, want := range []bool{false, true, false} {
		if got := c.serves(i, "grok-4.7"); got != want {
			t.Errorf("%s serves grok-4.7 = %v, want %v", c.Upstreams[i].Name, got, want)
		}
	}
	for _, model := range []string{"kimi-k2.7-code", "glm-5.3-flash"} {
		if got := c.Upstreams[0].Models[model]; got != model {
			t.Errorf("OpenCode Go mapping %q = %q, want identity mapping", model, got)
		}
		if got := c.Upstreams[1].Models[model]; got != "grok-4.7" {
			t.Errorf("xai failover mapping %q = %q, want grok-4.7", model, got)
		}
		if got := c.Upstreams[2].Models[model]; got != "qwen3-coder:30b" {
			t.Errorf("Ollama mapping %q = %q, want qwen3-coder:30b", model, got)
		}
	}
}

// waitDecisionLines polls for the decision log to contain n complete lines —
// the handler writes the decision after the response reaches the client, so
// an immediate read races it.
func waitDecisionLines(t *testing.T, path string, n int) []string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		b, _ := os.ReadFile(path)
		s := strings.TrimSpace(string(b))
		lines := strings.Split(s, "\n")
		if s != "" && len(lines) >= n && strings.HasSuffix(s, "}") {
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("decision log %s: want %d lines, have %q", path, n, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testHealth() HealthConfig {
	return HealthConfig{
		EjectAfter:    3,
		Window:        Duration(time.Minute),
		ProbeInterval: Duration(time.Hour), // no probes during tests
		Timeout:       Duration(5 * time.Second),
	}
}

// Component test: request passes through untouched, auth header injected from env.
func TestPassthrough(t *testing.T) {
	t.Setenv("TEST_ROUTER_KEY", "sekret")
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// echo request facts into headers to avoid shared-state races
		w.Header().Set("Echo-Auth", r.Header.Get("Authorization"))
		w.Header().Set("Echo-Path", r.URL.Path)
		io.WriteString(w, `{"object":"chat.completion"}`)
	}))
	defer fake.Close()

	cfg := &Config{
		Upstreams: []Upstream{{Name: "fake", URL: fake.URL, APIKeyEnv: "TEST_ROUTER_KEY"}},
		Health:    testHealth(),
	}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if got := string(body); got != `{"object":"chat.completion"}` {
		t.Errorf("body = %q", got)
	}
	if got := resp.Header.Get("Echo-Auth"); got != "Bearer sekret" {
		t.Errorf("auth = %q, want Bearer sekret", got)
	}
	if got := resp.Header.Get("Echo-Path"); got != "/v1/chat/completions" {
		t.Errorf("path = %q, want /v1/chat/completions", got)
	}
}

// Component test: SSE chunks reach the client before the upstream finishes the
// response. Fails (times out) if the proxy buffers instead of flushing per chunk.
func TestStreamingFlushPerChunk(t *testing.T) {
	release := make(chan struct{})
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		io.WriteString(w, "data: one\n\n")
		f.Flush()
		<-release // hold the stream open until the client has read chunk one
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer fake.Close()

	cfg := &Config{Upstreams: []Upstream{{Name: "fake", URL: fake.URL}}, Health: testHealth()}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/chat/completions", strings.NewReader(`{}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	r := bufio.NewReader(resp.Body)
	line, err := r.ReadString('\n') // blocks until timeout if proxy buffers
	if err != nil {
		t.Fatalf("reading first chunk: %v", err)
	}
	if !strings.Contains(line, "one") {
		t.Fatalf("first chunk = %q, want data: one", line)
	}
	close(release)
	rest, _ := io.ReadAll(r)
	if !strings.Contains(string(rest), "[DONE]") {
		t.Fatalf("rest = %q, want [DONE]", rest)
	}
}

// Component test: a dead primary falls through to the backup before the
// client sees anything — the chaos handler reports its name as the model.
func TestFailover(t *testing.T) {
	down := httptest.NewServer(chaos.Handler("primary", chaos.Profile{FailEvery: 1}))
	defer down.Close()
	backup := httptest.NewServer(chaos.Handler("backup", chaos.Profile{}))
	defer backup.Close()

	cfg := &Config{
		Mode:      "action",
		Upstreams: []Upstream{{Name: "primary", URL: down.URL}, {Name: "backup", URL: backup.URL}},
		Health:    testHealth(),
	}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	for i := 0; i < 5; i++ {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Model string `json:"model"`
		}
		err = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || out.Model != "backup" {
			t.Fatalf("req %d: status=%d model=%q err=%v, want 200 from backup", i, resp.StatusCode, out.Model, err)
		}
	}
}

func TestClientCancellationDoesNotAffectUpstreamHealth(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "decisions.jsonl")
	health := testHealth()
	health.EjectAfter = 1
	rt := newRouter(&Config{
		Mode:        "action",
		DecisionLog: logPath,
		Upstreams:   []Upstream{{Name: "primary", URL: "http://127.0.0.1:1"}, {Name: "backup", URL: "http://127.0.0.1:2"}},
		Health:      health,
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, chatPath, strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
	resp := httptest.NewRecorder()
	rt.ServeHTTP(resp, req)

	if got := rt.cells[0].State(); got != Healthy {
		t.Errorf("primary state = %s, want healthy after a client cancellation", got)
	}
	if got := rt.cells[1].State(); got != Healthy {
		t.Errorf("backup state = %s, want healthy after a client cancellation", got)
	}
	lines := waitDecisionLines(t, logPath, 1)
	var dec decision
	if err := json.Unmarshal([]byte(lines[0]), &dec); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(dec.Events, " "), "client_cancelled:primary") {
		t.Errorf("events = %v, want client_cancelled:primary", dec.Events)
	}
	if strings.Contains(strings.Join(dec.Events, " "), "failover_from:") || strings.Contains(strings.Join(dec.Events, " "), "would_failover_from:") {
		t.Errorf("client cancellation was recorded as an upstream failure: %v", dec.Events)
	}
}

// A cancelled half-open probe must give the probe slot back, or the
// upstream stays locked out until a canary happens to run.
func TestClientCancelledProbeReleasesSlot(t *testing.T) {
	health := testHealth()
	health.EjectAfter = 1
	health.ProbeInterval = Duration(time.Nanosecond)
	rt := newRouter(&Config{
		Mode:      "action",
		Upstreams: []Upstream{{Name: "primary", URL: "http://127.0.0.1:1"}},
		Health:    health,
	})
	rt.cells[0].Record(0, true) // eject

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, chatPath, strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
	rt.ServeHTTP(httptest.NewRecorder(), req)

	if !rt.cells[0].Allow() {
		t.Error("probe slot still held after the client cancelled the probe")
	}
}

// The common cancel: the user interrupts a stream after it started.
func TestClientCancelMidStreamIsNotUpstreamFailure(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "decisions.jsonl")
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // stream until the proxy hangs up
	}))
	defer fake.Close()
	health := testHealth()
	health.EjectAfter = 1
	rt := newRouter(&Config{
		Mode:        "action",
		DecisionLog: logPath,
		Upstreams:   []Upstream{{Name: "primary", URL: fake.URL}},
		Health:      health,
	})
	srv := httptest.NewServer(rt)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+chatPath, strings.NewReader(`{"model":"m"}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	resp.Body.Close()
	waitDecisionLines(t, logPath, 1) // logged after the outcome is recorded

	if got := rt.cells[0].State(); got != Healthy {
		t.Errorf("primary state = %s, want healthy after the client hung up mid-stream", got)
	}
}

func TestRateLimitStillFailsOver(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer primary.Close()
	backup := httptest.NewServer(chaos.Handler("backup", chaos.Profile{}))
	defer backup.Close()

	cfg := &Config{
		Mode:      "action",
		Upstreams: []Upstream{{Name: "primary", URL: primary.URL}, {Name: "backup", URL: backup.URL}},
		Health:    testHealth(),
	}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	resp, err := http.Post(srv.URL+chatPath, "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || out.Model != "backup" {
		t.Fatalf("status=%d model=%q, want 200 from backup after upstream 429", resp.StatusCode, out.Model)
	}
}

// Component test: after eject_after consecutive failures the primary stops
// receiving traffic entirely (no probes: interval is 1h in testHealth).
func TestEjectionStopsTraffic(t *testing.T) {
	var hits atomic.Int64
	downH := chaos.Handler("primary", chaos.Profile{FailEvery: 1})
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		downH.ServeHTTP(w, r)
	}))
	defer down.Close()
	backup := httptest.NewServer(chaos.Handler("backup", chaos.Profile{}))
	defer backup.Close()

	cfg := &Config{
		Mode:      "action",
		Upstreams: []Upstream{{Name: "primary", URL: down.URL}, {Name: "backup", URL: backup.URL}},
		Health:    testHealth(),
	}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	for i := 0; i < 10; i++ {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if h := hits.Load(); h != 3 {
		t.Errorf("primary hit %d times, want exactly eject_after (3)", h)
	}
}

// Component test: learn mode runs the decision loop but does not act — the
// first upstream serves everything, failures reach the client, and the
// would-be decisions land in the JSONL log.
func TestLearnModeObservesOnly(t *testing.T) {
	var backupHits atomic.Int64
	down := httptest.NewServer(chaos.Handler("primary", chaos.Profile{FailEvery: 1}))
	defer down.Close()
	backupH := chaos.Handler("backup", chaos.Profile{})
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		backupH.ServeHTTP(w, r)
	}))
	defer backup.Close()

	logPath := filepath.Join(t.TempDir(), "decisions.jsonl")
	cfg := &Config{
		Mode:        "learn",
		DecisionLog: logPath,
		Upstreams:   []Upstream{{Name: "primary", URL: down.URL}, {Name: "backup", URL: backup.URL}},
		Health:      testHealth(),
	}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	for i := 0; i < 4; i++ {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 500 {
			t.Fatalf("req %d: status = %d — learn mode must not hide the failure", i, resp.StatusCode)
		}
	}
	if h := backupHits.Load(); h != 0 {
		t.Errorf("backup hit %d times — learn mode must not shift traffic", h)
	}

	lines := waitDecisionLines(t, logPath, 4)
	var first, last decision
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[3]), &last); err != nil {
		t.Fatal(err)
	}
	if first.Mode != "learn" || first.Chose != "primary" {
		t.Errorf("first decision = %+v, want learn/primary", first)
	}
	if !strings.Contains(strings.Join(first.Events, " "), "would_failover_from:primary") {
		t.Errorf("first events = %v, want would_failover_from:primary", first.Events)
	}
	// after 3 hard failures the cell is ejected; the 4th decision records the would-be skip
	if !strings.Contains(strings.Join(last.Events, " "), "would_skip:primary(ejected)") {
		t.Errorf("last events = %v, want would_skip:primary(ejected)", last.Events)
	}
}

// Component test: action mode records the failover it actually performed.
func TestActionModeDecisionLog(t *testing.T) {
	down := httptest.NewServer(chaos.Handler("primary", chaos.Profile{FailEvery: 1}))
	defer down.Close()
	backup := httptest.NewServer(chaos.Handler("backup", chaos.Profile{}))
	defer backup.Close()

	logPath := filepath.Join(t.TempDir(), "decisions.jsonl")
	cfg := &Config{
		Mode:        "action",
		DecisionLog: logPath,
		Upstreams: []Upstream{
			{Name: "primary", URL: down.URL},
			{Name: "backup", URL: backup.URL, Models: map[string]string{"m": "backup-model"}},
		},
		Health: testHealth(),
	}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	lines := waitDecisionLines(t, logPath, 1)
	var dec decision
	if err := json.Unmarshal([]byte(lines[0]), &dec); err != nil {
		t.Fatal(err)
	}
	if dec.Mode != "action" || dec.Chose != "backup" || dec.Status != 200 {
		t.Errorf("decision = %+v, want action/backup/200", dec)
	}
	if dec.Model != "m" || dec.ProviderModel != "backup-model" {
		t.Errorf("decision models = %q/%q, want requested m and provider backup-model", dec.Model, dec.ProviderModel)
	}
	if !strings.Contains(strings.Join(dec.Events, " "), "failover_from:primary") {
		t.Errorf("events = %v, want failover_from:primary", dec.Events)
	}
}

// Component test: streaming works through failover — dead primary, backup streams.
func TestFailoverStreaming(t *testing.T) {
	down := httptest.NewServer(chaos.Handler("primary", chaos.Profile{FailEvery: 1}))
	defer down.Close()
	backup := httptest.NewServer(chaos.Handler("backup", chaos.Profile{Reply: "streamed reply"}))
	defer backup.Close()

	cfg := &Config{
		Mode:      "action",
		Upstreams: []Upstream{{Name: "primary", URL: down.URL}, {Name: "backup", URL: backup.URL}},
		Health:    testHealth(),
	}
	srv := httptest.NewServer(handler(cfg))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"backup"`) || !strings.Contains(string(body), "data: [DONE]") {
		t.Fatalf("stream = %q, want chunks from backup ending in [DONE]", body)
	}
}

// A model mapped by some upstream goes only to upstreams that map it; any
// other model goes everywhere, so alias-only and empty maps keep working.
func TestConfigServes(t *testing.T) {
	fleet := &Config{Upstreams: []Upstream{
		{Name: "opencode-go", Models: map[string]string{"kimi": "kimi"}},
		{Name: "xai", Models: map[string]string{"grok": "grok", "kimi": "grok"}},
		{Name: "local", Models: map[string]string{"kimi": "qwen"}},
	}}
	aliases := &Config{Upstreams: []Upstream{
		{Name: "openai"},
		{Name: "anthropic", Models: map[string]string{"gpt-4o": "claude-sonnet-5"}},
	}}
	for _, tc := range []struct {
		name  string
		cfg   *Config
		model string
		want  []bool
	}{
		{"claimed model skips upstreams that do not map it", fleet, "grok", []bool{false, true, false}},
		{"failover order follows the maps", fleet, "kimi", []bool{true, true, true}},
		{"unmapped model passes through everywhere", fleet, "deepseek", []bool{true, true, true}},
		{"no model is never filtered", fleet, "", []bool{true, true, true}},
		{"empty map accepts a model another upstream aliases", aliases, "gpt-4o", []bool{true, true}},
		{"alias target is not a claim", aliases, "claude-sonnet-5", []bool{true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i, want := range tc.want {
				if got := tc.cfg.serves(i, tc.model); got != want {
					t.Errorf("%s serves %q = %v, want %v", tc.cfg.Upstreams[i].Name, tc.model, got, want)
				}
			}
		})
	}
}
