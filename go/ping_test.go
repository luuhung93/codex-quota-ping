package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestAccountSwitchesPreserveAndOverrideLegacySelection(t *testing.T) {
	var cfg config
	if err := yaml.Unmarshal([]byte("run: true\nauth-index: abcdefabcdefabcd\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.selectedAccounts(); !reflect.DeepEqual(got, []string{"abcdefabcdefabcd"}) {
		t.Fatalf("legacy selection = %v", got)
	}
	raw := []byte("run: true\nauth-index: abcdefabcdefabcd\naccount-abcdefabcdefabcd: false\naccount-0123456789abcdef: true\naccount-1111111111111111: true\naccount-invalid: true\n")
	cfg = config{}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.selectedAccounts(); !reflect.DeepEqual(got, []string{"0123456789abcdef", "1111111111111111"}) {
		t.Fatalf("selected accounts = %v", got)
	}
	cfg.AccountSwitches["account-abcdefabcdefabcd"] = "off"
	cfg.AccountSwitches["account-0123456789abcdef"] = "on"
	if got := cfg.selectedAccounts(); !reflect.DeepEqual(got, []string{"0123456789abcdef", "1111111111111111"}) {
		t.Fatalf("selected accounts with persisted switches = %v", got)
	}
	cfg.Run = false
	if got := cfg.selectedAccounts(); len(got) != 0 {
		t.Fatalf("master paused but selected %v", got)
	}
}

func TestQuotaStateRetainsLegacyAndKeepsAccountsIndependent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"account_id":"old","reset_at":50100,"last_attempt_at":49950}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		account      string
		now, resetAt int64
		want         bool
	}{
		{"other", 50000, 50100, false},
		{"old", 50160, 68000, false},
		{"other", 50160, 68000, true},
		{"other", 50161, 68000, false},
	} {
		due, err := claimWindow(path, step.account, quotaWindow{ResetAt: step.resetAt}, true, step.now)
		if err != nil || due != step.want {
			t.Fatalf("%s at %d: due = %v, err = %v; want %v", step.account, step.now, due, err, step.want)
		}
	}
}

func TestAccountChangeKeepsOtherWorkerRunning(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"plugins":[]}`))
	}))
	defer server.Close()
	t.Cleanup(func() { setWorkers(config{}, "") })
	const first = "0123456789abcdef"
	const second = "1111111111111111"
	cfg := config{
		Run: true, ManagementURL: server.URL, Model: "test", StateFile: filepath.Join(t.TempDir(), "state.json"),
		AccountSwitches: map[string]any{"account-" + first: true, "account-" + second: true},
	}
	setWorkers(cfg, "test")
	firstWorker, secondWorker := workers.byIndex[first], workers.byIndex[second]
	if firstWorker == nil || secondWorker == nil {
		t.Fatal("expected a worker for each enabled account")
	}
	cfg.AccountSwitches["account-"+second] = false
	setWorkers(cfg, "test")
	if workers.byIndex[first] != firstWorker || workers.byIndex[second] != nil {
		t.Fatal("turning off the second account modified the first worker")
	}
	select {
	case <-secondWorker.done:
	default:
		t.Fatal("disabled account is still running")
	}
}

func TestPingSendsOnceAfterFiveHourRollover(t *testing.T) {
	now := time.Unix(50000, 0)
	var reset, used, pings atomic.Int64
	var active atomic.Bool
	active.Store(true)
	reset.Store(50030)
	used.Store(80)
	management := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Management-Key") != "test-key" {
			t.Error("missing management key")
		}
		if req.URL.Path == "/v0/management/plugins" {
			_ = json.NewEncoder(w).Encode(map[string]any{"plugins": []any{map[string]any{
				"id": "codex-quota-ping", "effective_enabled": active.Load(),
			}}})
			return
		}
		if req.URL.Path == "/v0/management/auth-files" {
			_, _ = w.Write([]byte(`{"files":[{"auth_index":"selected","provider":"codex","account_type":"oauth","id_token":{"chatgpt_account_id":"account"}}]}`))
			return
		}

		var call apiRequest
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			t.Error(err)
			return
		}
		if call.AuthIndex != "selected" || call.Header["Authorization"] != "Bearer $TOKEN$" || call.Header["ChatGPT-Account-Id"] != "account" {
			t.Errorf("incorrect account binding: %+v", call)
		}
		if call.URL == usageURL && call.Method == http.MethodGet {
			body, _ := json.Marshal(map[string]any{"rate_limit": map[string]any{
				"allowed": true, "primary_window": map[string]any{
					"limit_window_seconds": 18000, "reset_at": reset.Load(), "used_percent": used.Load(),
				},
			}})
			_ = json.NewEncoder(w).Encode(apiResponse{StatusCode: 200, Body: string(body)})
			return
		}
		if call.URL != responsesURL || call.Method != http.MethodPost {
			t.Errorf("unexpected upstream: %s %s", call.Method, call.URL)
			return
		}
		var ping struct {
			Input        []struct{ Content []struct{ Text string } } `json:"input"`
			Instructions string                                      `json:"instructions"`
		}
		if err := json.Unmarshal([]byte(call.Data), &ping); err != nil || len(ping.Input) != 1 || len(ping.Input[0].Content) != 1 || ping.Input[0].Content[0].Text != "hi" || ping.Instructions != "Reply with OK." {
			t.Errorf("unexpected ping payload: %s", call.Data)
		}
		pings.Add(1)
		_ = json.NewEncoder(w).Encode(apiResponse{StatusCode: 200, Body: "event: response.completed\ndata: {}\n\n"})
	}))
	defer management.Close()

	cfg := config{ManagementURL: management.URL, AuthIndex: "selected", Model: "gpt-5.6-terra", StateFile: filepath.Join(t.TempDir(), "state.json")}
	run := func(want int64) {
		t.Helper()
		if _, err := cfg.tick(context.Background(), "test-key", now); err != nil {
			t.Fatal(err)
		}
		if pings.Load() != want {
			t.Fatalf("sent %d pings, want %d", pings.Load(), want)
		}
	}
	run(0)
	now = time.Unix(50031, 0)
	run(0)
	reset.Store(68030)
	used.Store(0)
	now = time.Unix(50320, 0)
	active.Store(false)
	run(0)
	active.Store(true)
	run(1)
	run(1)
	now = time.Unix(68031, 0)
	reset.Store(86030)
	used.Store(10)
	run(1)
	now = time.Unix(86400, 0)
	reset.Store(104030)
	used.Store(0)
	run(1)
}

func TestNextQuotaCheckUsesKnownReset(t *testing.T) {
	now := time.Unix(50000, 0)
	for _, tc := range []struct {
		name    string
		resetAt int64
		want    time.Duration
	}{
		{"unknown reset", 0, time.Hour},
		{"reset more than an hour away", 58000, time.Hour},
		{"reset within the hour", 51200, 21 * time.Minute},
		{"same reset still reported 90 seconds later", 49910, 30 * time.Second},
		{"schedule the fifth check", 49730, 30 * time.Second},
		{"stop after the fifth check", 49700, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextQuotaCheck(now, tc.resetAt); got != tc.want {
				t.Fatalf("next check in %s, want %s", got, tc.want)
			}
		})
	}
}

func TestPingCooldownSurvivesStateReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	for _, step := range []struct {
		now, resetAt int64
		want         bool
	}{
		{50000, 50030, false},
		{50090, 50150, true},
		{50210, 68030, false},
		{68090, 86030, true},
	} {
		due, err := claimWindow(path, "account", quotaWindow{ResetAt: step.resetAt}, true, step.now)
		if err != nil || due != step.want {
			t.Fatalf("at %d, claim due = %v, err = %v; want %v", step.now, due, err, step.want)
		}
	}
}
