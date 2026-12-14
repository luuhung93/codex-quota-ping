//go:build darwin || linux || freebsd

package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	usageURL        = "https://chatgpt.com/backend-api/wham/usage"
	responsesURL    = "https://chatgpt.com/backend-api/codex/responses"
	pollInterval    = time.Hour
	resetCheckEvery = time.Minute
	maxResetAge     = 5 * resetCheckEvery
	pingCooldown    = 10 * time.Minute
)

type config struct {
	Run             bool           `yaml:"run"`
	ManagementURL   string         `yaml:"management-url"`
	AuthIndex       string         `yaml:"auth-index"`
	Model           string         `yaml:"model"`
	StateFile       string         `yaml:"state-file"`
	AccountSwitches map[string]any `yaml:",inline"`
}

func (cfg config) selectedAccounts() []string {
	if !cfg.Run {
		return nil
	}
	selected := make(map[string]bool)
	if index := strings.TrimSpace(cfg.AuthIndex); index != "" {
		selected[index] = true
	}
	for field, value := range cfg.AccountSwitches {
		index, accountField := strings.CutPrefix(field, "account-")
		if _, err := hex.DecodeString(index); !accountField || len(index) != 16 || err != nil {
			continue
		}
		switch value {
		case true, "on":
			selected[index] = true
		case false, "off":
			selected[index] = false
		}
	}
	var accounts []string
	for index, enabled := range selected {
		if enabled {
			accounts = append(accounts, index)
		}
	}
	slices.Sort(accounts)
	return accounts
}

type apiRequest struct {
	AuthIndex string            `json:"auth_index"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Header    map[string]string `json:"header"`
	Data      string            `json:"data,omitempty"`
}

type apiResponse struct {
	StatusCode int    `json:"status_code"`
	Body       string `json:"body"`
}

type quotaWindow struct {
	Seconds     int64    `json:"limit_window_seconds"`
	ResetAt     int64    `json:"reset_at"`
	UsedPercent *float64 `json:"used_percent"`
}

type state struct {
	AccountID     string `json:"account_id"`
	ResetAt       int64  `json:"reset_at"`
	LastAttemptAt int64  `json:"last_attempt_at,omitempty"`
}

type savedState struct {
	state                     // Decode the single-account format from v0.1.x.
	Accounts map[string]state `json:"accounts"`
}

var managementClient = &http.Client{
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (cfg config) validate(key string) error {
	u, err := url.Parse(cfg.ManagementURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" {
		return errors.New("management-url must be an HTTP loopback origin with a port")
	}
	if key == "" || strings.TrimSpace(cfg.Model) == "" || !filepath.IsAbs(cfg.StateFile) {
		return errors.New("run requires CPA_QUOTA_PING_MANAGEMENT_KEY, model and an absolute state-file")
	}
	return nil
}

func (cfg config) run(ctx context.Context, key string, observedReset *atomic.Int64) {
	for ctx.Err() == nil {
		resetAt, err := cfg.tick(ctx, key, time.Now())
		if resetAt > 0 || err == nil {
			observedReset.Store(resetAt)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: %v", pluginID, err)
		}
		timer := time.NewTimer(nextQuotaCheck(time.Now(), observedReset.Load()))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

func nextQuotaCheck(now time.Time, resetAt int64) time.Duration {
	if resetAt <= 0 {
		return pollInterval
	}
	untilReset := time.Unix(resetAt, 0).Sub(now)
	if untilReset > pollInterval {
		return pollInterval
	}
	if untilReset >= 0 {
		return untilReset + resetCheckEvery
	}
	if elapsed := -untilReset; elapsed < maxResetAge {
		return resetCheckEvery - elapsed%resetCheckEvery
	}
	return pollInterval
}

func (cfg config) tick(ctx context.Context, key string, now time.Time) (int64, error) {
	active, err := cfg.isActive(ctx, key)
	if err != nil || !active {
		return 0, err
	}
	account, err := cfg.account(ctx, key)
	if err != nil || account == "" {
		return 0, err
	}
	call := apiRequest{AuthIndex: cfg.AuthIndex, Method: http.MethodGet, URL: usageURL, Header: map[string]string{
		"Authorization": "Bearer $TOKEN$", "ChatGPT-Account-Id": account, "Accept": "application/json",
	}}
	body, err := cfg.apiCall(ctx, key, call)
	if err != nil {
		return 0, fmt.Errorf("read Codex quota: %w", err)
	}
	window, allowed, err := readQuota(body)
	if err != nil || window.ResetAt <= 0 {
		return 0, err
	}
	due, err := claimWindow(cfg.StateFile, account, window, allowed, now.Unix())
	if err != nil || !due {
		return window.ResetAt, err
	}
	return window.ResetAt, cfg.sendPing(ctx, key, call)
}

func (cfg config) sendPing(ctx context.Context, key string, call apiRequest) error {
	call.Method, call.URL = http.MethodPost, responsesURL
	call.Header["Accept"] = "text/event-stream"
	call.Header["Content-Type"] = "application/json"
	payload, err := json.Marshal(map[string]any{
		"model": cfg.Model, "stream": true, "store": false, "instructions": "Reply with OK.",
		"reasoning": map[string]string{"effort": "none"},
		"input":     []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]string{"type": "input_text", "text": "hi"}}}},
	})
	if err != nil {
		return err
	}
	call.Data = string(payload)
	reply, err := cfg.apiCall(ctx, key, call)
	if err != nil {
		return fmt.Errorf("Codex ping: %w", err)
	}
	if !completed(reply) {
		return errors.New("Codex ping finished without a response.completed event")
	}
	log.Printf("%s: sent one ping for the new 5h window", pluginID)
	return nil
}

func readQuota(body string) (quotaWindow, bool, error) {
	var quota struct {
		RateLimit struct {
			Allowed      *bool       `json:"allowed"`
			LimitReached bool        `json:"limit_reached"`
			Primary      quotaWindow `json:"primary_window"`
			Secondary    quotaWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if err := json.Unmarshal([]byte(body), &quota); err != nil {
		return quotaWindow{}, false, errors.New("invalid Codex quota response")
	}
	rate := quota.RateLimit
	allowed := !rate.LimitReached && (rate.Allowed == nil || *rate.Allowed)
	for _, window := range []quotaWindow{rate.Primary, rate.Secondary} {
		if window.UsedPercent != nil && *window.UsedPercent >= 100 {
			allowed = false
		}
	}
	for _, window := range []quotaWindow{rate.Primary, rate.Secondary} {
		if window.Seconds == 18000 {
			return window, allowed && window.UsedPercent != nil && *window.UsedPercent == 0, nil
		}
	}
	return quotaWindow{}, false, nil
}

func claimWindow(path, account string, window quotaWindow, allowed bool, now int64) (bool, error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, fmt.Errorf("open quota ping lock: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return false, fmt.Errorf("lock quota ping state: %w", err)
	}
	var saved savedState
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if json.Unmarshal(raw, &saved) != nil || (saved.Accounts == nil && (saved.AccountID == "" || saved.ResetAt <= 0)) {
			return false, errors.New("invalid quota ping state file")
		}
	case !errors.Is(err, os.ErrNotExist):
		return false, fmt.Errorf("read quota ping state: %w", err)
	}
	if saved.Accounts == nil {
		saved.Accounts = make(map[string]state)
		if saved.AccountID != "" {
			saved.Accounts[saved.AccountID] = saved.state
		}
	}
	old := saved.Accounts[account]
	if old.AccountID == account && window.ResetAt <= old.ResetAt {
		return false, nil
	}
	next := state{AccountID: account, ResetAt: window.ResetAt}
	if old.AccountID == account {
		next.LastAttemptAt = old.LastAttemptAt
	}
	// Record the window before sending. A crash or ambiguous failure must not resend it.
	due := old.AccountID == account && allowed && old.ResetAt <= now &&
		now-old.ResetAt <= int64(maxResetAge/time.Second) && window.ResetAt > now && window.ResetAt-old.ResetAt >= 30 &&
		(next.LastAttemptAt == 0 || now-next.LastAttemptAt >= int64(pingCooldown/time.Second))
	if due {
		next.LastAttemptAt = now
	}
	saved.Accounts[account] = next
	return due, writeState(path, saved.Accounts)
}

func writeState(path string, accounts map[string]state) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".quota-ping-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	errWrite := json.NewEncoder(file).Encode(struct {
		Accounts map[string]state `json:"accounts"`
	}{Accounts: accounts})
	if errWrite == nil {
		errWrite = file.Sync()
	}
	errClose := file.Close()
	if err := errors.Join(errWrite, errClose); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func completed(body string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		if strings.TrimSpace(line) == "event: response.completed" {
			return true
		}
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			var event struct {
				Type string `json:"type"`
			}
			if json.Unmarshal([]byte(data), &event) == nil && event.Type == "response.completed" {
				return true
			}
		}
	}
	return false
}

func (cfg config) isActive(ctx context.Context, key string) (bool, error) {
	var list struct {
		Plugins []struct {
			ID      string `json:"id"`
			Enabled bool   `json:"effective_enabled"`
		} `json:"plugins"`
	}
	if err := cfg.management(ctx, key, "/plugins", nil, &list); err != nil {
		return false, err
	}
	for _, plugin := range list.Plugins {
		if plugin.ID == pluginID {
			return plugin.Enabled, nil
		}
	}
	return false, nil
}

func (cfg config) account(ctx context.Context, key string) (string, error) {
	var list struct {
		Files []struct {
			AuthIndex   string `json:"auth_index"`
			Provider    string `json:"provider"`
			AccountType string `json:"account_type"`
			Disabled    bool   `json:"disabled"`
			Status      string `json:"status"`
			Claims      struct {
				AccountID string `json:"chatgpt_account_id"`
			} `json:"id_token"`
		} `json:"files"`
	}
	if err := cfg.management(ctx, key, "/auth-files", nil, &list); err != nil {
		return "", err
	}
	for _, file := range list.Files {
		if file.AuthIndex == cfg.AuthIndex && file.Provider == "codex" && file.AccountType == "oauth" &&
			!file.Disabled && file.Status != "disabled" && file.Claims.AccountID != "" {
			return file.Claims.AccountID, nil
		}
	}
	return "", errors.New("configured auth-index is not an enabled Codex OAuth account with a ChatGPT account ID")
}

func (cfg config) apiCall(ctx context.Context, key string, call apiRequest) (string, error) {
	var result apiResponse
	if err := cfg.management(ctx, key, "/api-call", call, &result); err != nil {
		return "", err
	}
	if result.StatusCode < 200 || result.StatusCode >= 300 {
		return "", fmt.Errorf("upstream HTTP %d", result.StatusCode)
	}
	return result.Body, nil
}

func (cfg config) management(ctx context.Context, key, path string, payload any, result any) error {
	// Bound the local management call so stopping the worker can cancel it.
	ctx, cancel := context.WithTimeout(ctx, 65*time.Second)
	defer cancel()
	method := http.MethodGet
	var body io.Reader
	if payload != nil {
		method = http.MethodPost
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, cfg.ManagementURL+"/v0/management"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Management-Key", key)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := managementClient.Do(req)
	if err != nil {
		return fmt.Errorf("management %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("management %s: HTTP %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(result); err != nil {
		return fmt.Errorf("invalid management response from %s", path)
	}
	return nil
}
