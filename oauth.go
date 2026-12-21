package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// OpenCode's public device-flow client. This is not a user secret.
const xaiPublicClientID = "b1a00492-073a-47ea-816f-4c329264a828"

const xaiTokenURL = "https://auth.x.ai/oauth2/token"

// A hung token endpoint must fail, not hold oauthMu forever.
var oauthClient = &http.Client{Timeout: 10 * time.Second}

type OAuth struct {
	Provider string `yaml:"provider"`
	Store    string `yaml:"store"`
	ClientID string `yaml:"client_id"`
	TokenURL string `yaml:"token_url"`
}

type oauthToken struct {
	access  string
	refresh string
	expires time.Time
}

var (
	oauthMu    sync.Mutex
	oauthCache = map[string]oauthToken{}
)

func (o *OAuth) normalized() OAuth {
	if o == nil {
		return OAuth{}
	}
	out := *o
	out.Provider = strings.ToLower(out.Provider)
	if out.Provider == "xai" {
		if out.Store == "" {
			out.Store = "~/.local/share/opencode/auth.json"
		}
		if out.ClientID == "" {
			out.ClientID = xaiPublicClientID
		}
		if out.TokenURL == "" {
			out.TokenURL = xaiTokenURL
		}
	}
	out.Store = expandHome(out.Store)
	return out
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return path
}

func bearerFor(u Upstream) (string, error) {
	if u.OAuth == nil || u.OAuth.Provider == "" {
		if u.APIKeyEnv == "" {
			return "", nil
		}
		return os.Getenv(u.APIKeyEnv), nil
	}
	cfg := u.OAuth.normalized()
	if cfg.Provider != "xai" {
		return "", fmt.Errorf("upstream %q: unsupported oauth provider %q", u.Name, cfg.Provider)
	}
	return xaiAccessToken(cfg)
}

func xaiAccessToken(cfg OAuth) (string, error) {
	key := cfg.Store + "\x00" + cfg.Provider
	// ponytail: one global lock held across the refresh round-trip (bounded by
	// oauthClient's timeout); per-store singleflight if refresh latency hurts.
	oauthMu.Lock()
	defer oauthMu.Unlock()
	if tok, ok := oauthCache[key]; ok && time.Until(tok.expires) > 2*time.Minute && tok.access != "" {
		return tok.access, nil
	}
	tok, err := readOAuth(cfg.Store, cfg.Provider)
	if err != nil {
		return "", err
	}
	if tok.access == "" || time.Until(tok.expires) <= 2*time.Minute {
		tok, err = refreshXAI(cfg, tok.refresh)
		if err != nil {
			return "", err
		}
		// Cache before persisting: xAI may have rotated the refresh token, and
		// dropping it on a failed write would lock OpenCode out too.
		oauthCache[key] = tok
		if err := writeOAuth(cfg.Store, cfg.Provider, tok); err != nil {
			slog.Warn("oauth store not updated; using refreshed token from memory", "store", cfg.Store, "err", err)
		}
	}
	oauthCache[key] = tok
	return tok.access, nil
}

func readOAuth(path, provider string) (oauthToken, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return oauthToken{}, fmt.Errorf("read oauth store: %w", err)
	}
	var store map[string]struct {
		Type    string `json:"type"`
		Access  string `json:"access"`
		Refresh string `json:"refresh"`
		Expires int64  `json:"expires"`
	}
	if err := json.Unmarshal(b, &store); err != nil {
		return oauthToken{}, fmt.Errorf("parse oauth store: %w", err)
	}
	item, ok := store[provider]
	if !ok || item.Type != "oauth" {
		return oauthToken{}, fmt.Errorf("oauth store has no %s subscription", provider)
	}
	return oauthToken{access: item.Access, refresh: item.Refresh, expires: time.UnixMilli(item.Expires)}, nil
}

func refreshXAI(cfg OAuth, refresh string) (oauthToken, error) {
	if refresh == "" {
		return oauthToken{}, fmt.Errorf("xai oauth refresh token is missing")
	}
	body := url.Values{}
	body.Set("grant_type", "refresh_token")
	body.Set("refresh_token", refresh)
	body.Set("client_id", cfg.ClientID)
	req, err := http.NewRequest(http.MethodPost, cfg.TokenURL, strings.NewReader(body.Encode()))
	if err != nil {
		return oauthToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := oauthClient.Do(req)
	if err != nil {
		return oauthToken{}, err
	}
	defer resp.Body.Close()
	var got struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		return oauthToken{}, err
	}
	if resp.StatusCode != http.StatusOK || got.AccessToken == "" {
		return oauthToken{}, fmt.Errorf("xai token refresh failed: %s", resp.Status)
	}
	if got.RefreshToken == "" {
		got.RefreshToken = refresh
	}
	if got.ExpiresIn <= 0 {
		got.ExpiresIn = 3600
	}
	return oauthToken{access: got.AccessToken, refresh: got.RefreshToken, expires: time.Now().Add(time.Duration(got.ExpiresIn) * time.Second)}, nil
}

func writeOAuth(path, provider string, tok oauthToken) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var store map[string]map[string]any
	if err := json.Unmarshal(b, &store); err != nil {
		return err
	}
	item := store[provider]
	if item == nil {
		item = map[string]any{}
		store[provider] = item
	}
	item["type"] = "oauth"
	item["access"] = tok.access
	item["refresh"] = tok.refresh
	item["expires"] = tok.expires.UnixMilli()
	out, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".auth-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(out, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
