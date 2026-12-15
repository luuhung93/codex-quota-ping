package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	void* call;
	void* free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);
*/
import "C"

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"gopkg.in/yaml.v3"
)

const pluginID = "codex-quota-ping"

//go:embed accounts.html
var accountsPage []byte

type accountWorker struct {
	cfg     config
	key     string
	cancel  context.CancelFunc
	done    chan struct{}
	resetAt atomic.Int64
}

var workers = struct {
	sync.Mutex
	byIndex    map[string]*accountWorker
	setupError string
}{byIndex: make(map[string]*accountWorker)}

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(_ *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	plugin.abi_version = 1
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil || requestLen > 1<<20 {
		writeResponse(response, errorEnvelope("invalid method or request size"))
		return 1
	}
	var requestBytes []byte
	if request != nil && requestLen > 0 {
		requestBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, errHandle := handleMethod(C.GoString(method), requestBytes)
	if errHandle != nil {
		writeResponse(response, errorEnvelope(errHandle.Error()))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, len C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	setWorkers(config{}, "")
}

func handleMethod(method string, raw []byte) ([]byte, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		var request struct {
			ConfigYAML []byte `json:"config_yaml"`
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		var cfg config
		if err := yaml.Unmarshal(request.ConfigYAML, &cfg); err != nil {
			return nil, fmt.Errorf("invalid quota ping configuration")
		}
		key, setupError := cfg.setup()
		workers.Lock()
		workers.setupError = setupError
		workers.Unlock()
		if setupError != "" {
			cfg.Run = false
		}
		setWorkers(cfg, key)
		return []byte(`{"ok":true,"result":{"schema_version":1,"metadata":{"Name":"Codex Quota Ping","Version":"0.2.2","Author":"luuhung93","GitHubRepository":"https://github.com/luuhung93/codex-quota-ping"},"capabilities":{"management_api":true}}}`), nil
	case "management.register":
		return []byte(`{"ok":true,"result":{"routes":[{"Method":"GET","Path":"/plugins/codex-quota-ping/status"}],"resources":[{"Path":"/accounts","Menu":"Codex Quota Ping","Description":"Manage Auto Ping for each Codex OAuth credential."}]}}`), nil
	case "management.handle":
		var request struct{ Path string }
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		if request.Path == "/v0/resource/plugins/codex-quota-ping/accounts" {
			return managementResponse("text/html; charset=utf-8", accountsPage)
		}
		workers.Lock()
		status := map[string]any{"worker_configured": len(workers.byIndex) > 0}
		if workers.setupError != "" {
			status["setup_error"] = workers.setupError
		}
		if len(workers.byIndex) > 0 {
			resets := make(map[string]string, len(workers.byIndex))
			for index, worker := range workers.byIndex {
				resets[index] = ""
				if resetAt := worker.resetAt.Load(); resetAt > 0 {
					resets[index] = time.Unix(resetAt, 0).UTC().Format(time.RFC3339)
					if len(workers.byIndex) == 1 {
						status["reset_at"] = resets[index]
					}
				}
			}
			status["accounts"] = resets
		}
		workers.Unlock()
		body, _ := json.Marshal(status)
		return managementResponse("application/json", body)
	default:
		return errorEnvelope("unknown method"), nil
	}
}

func (cfg *config) setup() (string, string) {
	key := strings.TrimSpace(os.Getenv("CPA_QUOTA_PING_MANAGEMENT_KEY"))
	if key == "" {
		key = strings.TrimSpace(os.Getenv("MANAGEMENT_PASSWORD"))
	}
	if cfg.ManagementURL == "" {
		cfg.ManagementURL = "http://127.0.0.1:8317"
	}
	if cfg.Model == "" {
		cfg.Model = "gpt-5.6-terra"
	}
	if cfg.StateFile == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", "Set state-file to an absolute path writable by CLIProxyAPI."
		}
		cfg.StateFile = filepath.Join(dir, pluginID, "state.json")
	}
	if key == "" {
		return "", "Set MANAGEMENT_PASSWORD or CPA_QUOTA_PING_MANAGEMENT_KEY in the server environment, then restart CLIProxyAPI."
	}
	if err := cfg.validate(key); err != nil {
		return "", err.Error()
	}
	if len(cfg.selectedAccounts()) > 0 {
		if err := os.MkdirAll(filepath.Dir(cfg.StateFile), 0700); err != nil {
			return "", "The quota state directory is not writable."
		}
	}
	return key, ""
}

func managementResponse(contentType string, body []byte) ([]byte, error) {
	return json.Marshal(map[string]any{"ok": true, "result": map[string]any{
		"StatusCode": 200,
		"Headers":    map[string][]string{"Content-Type": {contentType}, "Cache-Control": {"no-store"}},
		"Body":       body,
	}})
}

func setWorkers(cfg config, key string) {
	workers.Lock()
	defer workers.Unlock()
	selected := cfg.selectedAccounts()
	for index, worker := range workers.byIndex {
		if slices.Contains(selected, index) && worker.key == key && worker.cfg.ManagementURL == cfg.ManagementURL &&
			worker.cfg.Model == cfg.Model && worker.cfg.StateFile == cfg.StateFile {
			continue
		}
		worker.cancel()
		<-worker.done
		delete(workers.byIndex, index)
	}
	for _, index := range selected {
		if workers.byIndex[index] != nil {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		accountCfg := cfg
		accountCfg.AuthIndex, accountCfg.AccountSwitches = index, nil
		worker := &accountWorker{cfg: accountCfg, key: key, cancel: cancel, done: make(chan struct{})}
		workers.byIndex[index] = worker
		go func() {
			defer close(worker.done)
			worker.cfg.run(ctx, worker.key, &worker.resetAt)
		}()
	}
}

func errorEnvelope(message string) []byte {
	data, _ := json.Marshal(map[string]any{"ok": false, "error": map[string]string{"code": "plugin_error", "message": message}})
	return data
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
