// llm-resiliency-router: an OpenAI-compatible reverse proxy for LLM upstreams.
// Priority failover across health cells (ejection + half-open probes), with
// learn/action modes and a JSONL decision log. Canary evals and hedging
// arrive later in M3 (see SPEC.md).
package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/jamesponwith/llm-resiliency-router/chaos"
	"gopkg.in/yaml.v3"
)

// Duration parses "60s"-style YAML values (yaml.v3 has no native support).
type Duration = chaos.Duration

type Upstream struct {
	Name      string            `yaml:"name"`
	Kind      string            `yaml:"kind"` // openai | anthropic | ollama ("" = openai)
	URL       string            `yaml:"url"`
	APIKeyEnv string            `yaml:"api_key_env"`
	OAuth     *OAuth            `yaml:"oauth,omitempty"`
	Models    map[string]string `yaml:"models"` // requested-model → provider-model
}

// serves reports whether upstream i can take a requested model. A model some
// upstream maps is "claimed": it goes only to upstreams that map it, in config
// order, so grok skips OpenCode Go and a kimi→grok entry puts xAI in kimi's
// failover chain. Unclaimed models, and upstreams with no map, pass through
// unchanged, so alias-only and older configs keep working.
func (c *Config) serves(i int, model string) bool {
	u := c.Upstreams[i]
	if model == "" || len(u.Models) == 0 {
		return true
	}
	if _, ok := u.Models[model]; ok {
		return true
	}
	for _, o := range c.Upstreams {
		if _, ok := o.Models[model]; ok {
			return false
		}
	}
	return true
}

type HealthConfig struct {
	EjectAfter    int      `yaml:"eject_after"`    // consecutive hard failures before ejection
	Window        Duration `yaml:"window"`         // p95 window for the degraded signal
	DegradeP95    Duration `yaml:"degrade_p95"`    // 0 = disabled
	ProbeInterval Duration `yaml:"probe_interval"` // half-open probe cadence while ejected
	Timeout       Duration `yaml:"timeout"`        // upstream response-header timeout
}

type Config struct {
	Mode        string       `yaml:"mode"` // learn (observe + log only, default) | action (shift traffic)
	Listen      string       `yaml:"listen"`
	DecisionLog string       `yaml:"decision_log"` // JSONL path; "" disables (loadConfig defaults it)
	HedgeAfter  Duration     `yaml:"hedge_after"`  // no first token by then → race the next upstream; 0 = off (spends money)
	Upstreams   []Upstream   `yaml:"upstreams"`    // priority order: first is preferred
	Health      HealthConfig `yaml:"health"`
	Canary      CanaryConfig `yaml:"canary"`
}

var defaultURLs = map[string]string{
	"openai":    "https://api.openai.com",
	"anthropic": "https://api.anthropic.com",
	"ollama":    "http://localhost:11434",
}

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Mode = cmp.Or(c.Mode, "learn") // ship learn first; flip to action when the decisions look right
	if c.Mode != "learn" && c.Mode != "action" {
		return nil, fmt.Errorf("%s: mode must be learn or action, got %q", path, c.Mode)
	}
	c.Listen = cmp.Or(c.Listen, "127.0.0.1:8484") // ADR 0004: exposure is opt-in
	c.DecisionLog = cmp.Or(c.DecisionLog, "decisions.jsonl")
	c.Health.EjectAfter = cmp.Or(c.Health.EjectAfter, 3)
	c.Health.Window = cmp.Or(c.Health.Window, Duration(60*time.Second))
	c.Health.ProbeInterval = cmp.Or(c.Health.ProbeInterval, Duration(15*time.Second))
	c.Health.Timeout = cmp.Or(c.Health.Timeout, Duration(30*time.Second))
	if c.Canary.Interval > 0 {
		c.Canary.Prompts = cmp.Or(c.Canary.Prompts, "canary/prompts.yaml")
		if c.Canary.Model == "" {
			return nil, fmt.Errorf("%s: canary.model required when canary.interval is set", path)
		}
	}
	if len(c.Upstreams) == 0 {
		return nil, fmt.Errorf("%s: at least one upstream required", path)
	}
	for i := range c.Upstreams {
		u := &c.Upstreams[i]
		if u.Kind == "" {
			u.Kind = "openai"
		}
		if _, ok := defaultURLs[u.Kind]; !ok {
			return nil, fmt.Errorf("upstream %q: unknown kind %q", u.Name, u.Kind)
		}
		if u.URL == "" {
			u.URL = defaultURLs[u.Kind]
		}
		p, err := url.Parse(u.URL)
		if err != nil || p.Scheme == "" || p.Host == "" {
			return nil, fmt.Errorf("upstream %q: invalid url %q", u.Name, u.URL)
		}
	}
	return &c, nil
}

// router is the shared state behind the HTTP handler and the canary loop:
// one health cell per upstream, the decision log, and the upstream client.
type router struct {
	cfg     *Config
	cells   []*Cell
	checks  []canaryCheck
	dlog    *decisionLog
	client  *http.Client
	learn   bool
	m       *metrics
	promh   http.Handler
	reachMu sync.Mutex
	reachAt time.Time
	reachOK []bool
}

func handler(c *Config) http.Handler { return newRouter(c) }

func newRouter(c *Config) *router {
	rt := &router{
		cfg:   c,
		cells: make([]*Cell, len(c.Upstreams)),
		dlog:  newDecisionLog(c.DecisionLog),
		client: &http.Client{Transport: &http.Transport{
			ResponseHeaderTimeout: time.Duration(c.Health.Timeout),
		}},
		learn: c.Mode != "action", // a zero-value Config counts as learn, same as loadConfig
		m:     newMetrics(),
	}
	rt.promh = rt.metricsHandler()
	for i := range c.Upstreams {
		rt.cells[i] = newCell(c.Health)
	}
	if c.Canary.Interval > 0 {
		checks, err := loadChecks(c.Canary.Prompts)
		if err != nil {
			slog.Error("canary disabled", "err", err)
		} else {
			rt.checks = checks
			go rt.canaryLoop()
		}
	}
	return rt
}

// nextAllowed returns the first upstream index >= start whose cell admits
// traffic, or -1. Allow may consume that cell's half-open probe slot, so
// callers must actually send to the returned index.
func (rt *router) nextAllowed(start int, model string) int {
	for j := start; j < len(rt.cfg.Upstreams); j++ {
		if !rt.cfg.serves(j, model) {
			continue
		}
		if rt.cells[j].Allow() {
			return j
		}
	}
	return -1
}

// ServeHTTP tries upstreams in config order, skipping ejected cells. A hard
// failure (transport error, timeout, 429, 5xx) before anything is written to
// the client falls through to the next upstream — the client never sees it.
// In learn mode the decision loop runs but does not act: the first upstream
// serves every request, would-be skips and failovers are only logged, and
// the client sees any failure the engine would have hidden.
func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path { // router-local endpoints; everything else is proxied
	case "/metrics":
		rt.promh.ServeHTTP(w, r)
		return
	case "/status":
		rt.statusPage(w, r)
		return
	case "/status.json":
		rt.statusJSON(w, r)
		return
	case "/healthz":
		rt.healthz(w, r)
		return
	}
	c := rt.cfg
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, `{"error":{"message":"reading request body"}}`, http.StatusBadRequest)
		return
	}
	var meta chatMeta
	_ = json.Unmarshal(body, &meta) // non-JSON or empty body: zero meta is fine
	start := time.Now()
	var events []string
	logDec := func(chose string, status int) {
		providerModel := ""
		if chose != "" {
			for _, upstream := range c.Upstreams {
				if upstream.Name != chose {
					continue
				}
				providerModel = upstream.Models[meta.Model]
				if providerModel == "" {
					providerModel = meta.Model
				}
				break
			}
		}
		rt.dlog.write(decision{Mode: c.Mode, Path: r.URL.Path, Model: meta.Model, ProviderModel: providerModel, Chose: chose,
			Status: status, DurMS: time.Since(start).Milliseconds(), Events: events})
	}
	for i := 0; i < len(c.Upstreams); i++ {
		u, cell := c.Upstreams[i], rt.cells[i]
		if !c.serves(i, meta.Model) {
			events = append(events, "skip:"+u.Name+"(model)")
			continue
		}
		if !rt.learn && !cell.Allow() {
			events = append(events, "skip:"+u.Name+"("+cell.State().String()+")")
			continue
		}
		if rt.learn {
			if s := cell.State(); s == Ejected || s == HalfOpen {
				events = append(events, "would_skip:"+u.Name+"("+s.String()+")")
			}
		}
		if !rt.learn && rt.cfg.HedgeAfter > 0 {
			if j := rt.nextAllowed(i+1, meta.Model); j >= 0 {
				res, fired := rt.hedged(r, body, meta, i, j)
				if fired {
					events = append(events, "hedge_fired:"+c.Upstreams[j].Name)
					rt.m.hedgeFired.Inc()
				}
				if !res.ok() {
					// both attempts already recorded their failures; resume after j
					events = append(events, fmt.Sprintf("hedge_pair_failed:%s,%s", u.Name, c.Upstreams[j].Name))
					i = j
					continue
				}
				wu, wcell := c.Upstreams[res.i], rt.cells[res.i]
				if res.i != i {
					events = append(events, "hedge_won:"+wu.Name)
					rt.m.hedgeWon.Inc()
				}
				werr := adapterFor(wu).writeResponse(w, res.resp, meta)
				wcell.Record(res.dur, werr != nil && r.Context().Err() == nil)
				rt.m.requests.WithLabelValues(wu.Name, "ok").Inc()
				rt.m.duration.WithLabelValues(wu.Name).Observe(res.dur.Seconds())
				slog.Info("proxied", "upstream", wu.Name, "cell", wcell.State().String(),
					"method", r.Method, "path", r.URL.Path, "status", res.resp.StatusCode,
					"dur", time.Since(start).Round(time.Millisecond), "midstream_err", werr)
				logDec(wu.Name, res.resp.StatusCode)
				return
			}
		}
		a := adapterFor(u)
		tryStart := time.Now()
		resp, err := a.roundTrip(rt.client, r, u, body, meta)
		if err != nil && r.Context().Err() != nil {
			// OpenCode and other agentic clients may cancel an auxiliary or
			// superseded request after they already have the answer they need.
			// That is client behavior, not evidence this upstream is unhealthy;
			// counting it would eventually eject a healthy subscription in action
			// mode. A timeout from rt.client leaves the parent request context live
			// and still follows the normal failure path below.
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			events = append(events, "client_cancelled:"+u.Name)
			slog.Debug("client cancelled upstream request", "upstream", u.Name, "path", r.URL.Path)
			cell.Release()
			logDec(u.Name, 0)
			return
		}
		if err != nil || resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			cell.Record(time.Since(tryStart), true)
			rt.m.requests.WithLabelValues(u.Name, "hard_fail").Inc()
			slog.Warn("upstream hard failure", "upstream", u.Name, "cell", cell.State().String(),
				"status", status, "err", err)
			if !rt.learn {
				events = append(events, fmt.Sprintf("failover_from:%s(status=%d)", u.Name, status))
				rt.m.failovers.WithLabelValues(u.Name).Inc()
				if resp != nil {
					resp.Body.Close()
				}
				continue
			}
			// learn observes but does not shift traffic: the client sees this.
			events = append(events, fmt.Sprintf("would_failover_from:%s(status=%d)", u.Name, status))
			if resp != nil {
				_ = copyResponse(w, resp)
			} else {
				status = http.StatusBadGateway
				http.Error(w, `{"error":{"message":"upstream unavailable"}}`, status)
			}
			logDec(u.Name, status)
			return
		}
		werr := a.writeResponse(w, resp, meta)
		cell.Record(time.Since(tryStart), werr != nil && r.Context().Err() == nil)
		rt.m.requests.WithLabelValues(u.Name, "ok").Inc()
		rt.m.duration.WithLabelValues(u.Name).Observe(time.Since(tryStart).Seconds())
		slog.Info("proxied", "upstream", u.Name, "cell", cell.State().String(),
			"method", r.Method, "path", r.URL.Path, "status", resp.StatusCode,
			"dur", time.Since(tryStart).Round(time.Millisecond), "midstream_err", werr)
		logDec(u.Name, resp.StatusCode)
		return
	}
	http.Error(w, `{"error":{"message":"all upstreams unavailable"}}`, http.StatusBadGateway)
	logDec("", http.StatusBadGateway)
}

// exposed reports whether listen accepts connections from beyond this host.
func exposed(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return true
	}
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	if exposed(cfg.Listen) {
		slog.Warn("listening beyond this host with no authentication: anyone who can reach it spends the configured provider credentials (ADR 0004)",
			"addr", cfg.Listen)
	}
	slog.Info("listening", "addr", cfg.Listen, "mode", cfg.Mode,
		"upstreams", len(cfg.Upstreams), "first", cfg.Upstreams[0].Name)
	if err := http.ListenAndServe(cfg.Listen, handler(cfg)); err != nil {
		slog.Error("server", "err", err)
		os.Exit(1)
	}
}
