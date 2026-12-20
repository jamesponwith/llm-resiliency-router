package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"
)

// statusHTML is the single-page status UI: no build step, no assets, polls
// /status.json every 2s. Terminal aesthetic to match jamesponwith.github.io.
const statusHTML = `<!doctype html>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>llm-resiliency-router</title>
<style>
body{background:#0b0e0c;color:#c7d0c9;font:14px/1.5 ui-monospace,SFMono-Regular,Menlo,monospace;max-width:900px;margin:2rem auto;padding:0 1rem}
h1{color:#7ee787;font-size:16px;font-weight:600}h1::before{content:"$ ";color:#8b949e}
table{border-collapse:collapse;width:100%;margin:0 0 1.5rem}
td,th{text-align:left;padding:.3rem .8rem;border-bottom:1px solid #1c231e}
th{color:#8b949e;font-weight:400}
.healthy,.up{color:#7ee787}.degraded{color:#e3b341}.ejected,.down{color:#f85149}.half-open{color:#79c0ff}
#d div{white-space:nowrap;overflow:hidden;text-overflow:ellipsis;color:#8b949e}
.mode{color:#e3b341}a{color:#79c0ff}
footer{margin-top:1.5rem;color:#30363d}
</style>
<h1>llm-resiliency-router <span class="mode" id="m"></span></h1>
<table><thead><tr><th>upstream</th><th>kind</th><th>cell</th><th>reach</th></tr></thead><tbody id="u"></tbody></table>
<h1>recent decisions</h1><div id="d"></div>
<footer><a href="/metrics">/metrics</a> · <a href="/status.json">/status.json</a></footer>
<script>
async function tick(){
  var s = await (await fetch("/status.json")).json();
  document.getElementById("m").textContent = "[" + s.mode + "]";
  document.getElementById("u").innerHTML = s.upstreams.map(function(u){
    var reach = u.reachable ? "up" : "down";
    return "<tr><td>"+u.name+"</td><td>"+u.kind+"</td><td class='"+u.state+"'>"+u.state+"</td><td class='"+reach+"'>"+reach+"</td></tr>";
  }).join("");
  document.getElementById("d").innerHTML = (s.decisions||[]).map(function(d){
    return "<div>"+d.ts.slice(11,19)+"  "+d.path+" → "+(d.chose||"-")+"  "+d.status+"  "+
      d.dur_ms+"ms  "+(d.events||[]).join(" ")+"</div>";
  }).join("");
}
tick(); setInterval(tick, 2000);
</script>`

func (rt *router) statusJSON(w http.ResponseWriter, _ *http.Request) {
	type up struct {
		Name      string   `json:"name"`
		Kind      string   `json:"kind"`
		State     string   `json:"state"`
		Reachable bool     `json:"reachable"`
		Models    []string `json:"models,omitempty"`
	}
	reach := rt.upstreamReachable()
	ups := make([]up, len(rt.cfg.Upstreams))
	for i, u := range rt.cfg.Upstreams {
		ups[i] = up{u.Name, u.Kind, rt.cells[i].State().String(), reach[i], modelAliases(u.Models)}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"mode": rt.cfg.Mode, "upstreams": ups, "decisions": rt.dlog.last(),
	})
}

// upstreamReachable is a liveness dial, not a cell outcome. A fallback that
// has never served traffic is still "healthy" in the ejection sense; this
// says whether a failover would have anywhere to go. The cache keeps the
// status page from dialing upstreams on every two-second poll.
func (rt *router) upstreamReachable() []bool {
	rt.reachMu.Lock()
	if rt.reachOK != nil && time.Since(rt.reachAt) < 5*time.Second {
		out := append([]bool(nil), rt.reachOK...)
		rt.reachMu.Unlock()
		return out
	}
	rt.reachMu.Unlock()

	ok := probeUpstreams(rt.cfg.Upstreams)
	rt.reachMu.Lock()
	rt.reachAt = time.Now()
	rt.reachOK = ok
	out := append([]bool(nil), ok...)
	rt.reachMu.Unlock()
	return out
}

func probeUpstreams(ups []Upstream) []bool {
	ok := make([]bool, len(ups))
	var wg sync.WaitGroup
	for i, u := range ups {
		wg.Add(1)
		go func(i int, u Upstream) {
			defer wg.Done()
			ok[i] = dialUpstream(u, 200*time.Millisecond)
		}(i, u)
	}
	wg.Wait()
	return ok
}

func dialUpstream(u Upstream, timeout time.Duration) bool {
	raw := u.URL
	if raw == "" {
		raw = defaultURLs[u.Kind]
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" {
		return false
	}
	port := parsed.Port()
	if port == "" {
		if parsed.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(parsed.Hostname(), port), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func modelAliases(models map[string]string) []string {
	if len(models) == 0 {
		return nil
	}
	keys := make([]string, 0, len(models))
	for key := range models {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (rt *router) statusPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, statusHTML)
}
