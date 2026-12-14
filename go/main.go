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
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"gopkg.in/yaml.v3"
)

const pluginID = "codex-quota-ping"

var worker struct {
	sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	resetAt atomic.Int64
}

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
	setWorker(config{}, "")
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
		key := strings.TrimSpace(os.Getenv("CPA_QUOTA_PING_MANAGEMENT_KEY"))
		if cfg.Run {
			if err := cfg.validate(key); err != nil {
				return nil, err
			}
		}
		setWorker(cfg, key)
		return []byte(`{"ok":true,"result":{"schema_version":1,"metadata":{"Name":"Codex Quota Ping","Version":"0.1.1","Author":"luuhung93","GitHubRepository":"https://github.com/luuhung93/codex-quota-ping"},"capabilities":{"management_api":true}}}`), nil
	case "management.register":
		return []byte(`{"ok":true,"result":{"routes":[{"Method":"GET","Path":"/plugins/codex-quota-ping/status"}]}}`), nil
	case "management.handle":
		worker.Lock()
		status := map[string]any{"worker_configured": worker.cancel != nil}
		if resetAt := worker.resetAt.Load(); resetAt > 0 {
			status["reset_at"] = time.Unix(resetAt, 0).UTC().Format(time.RFC3339)
		}
		worker.Unlock()
		body, _ := json.Marshal(status)
		return json.Marshal(map[string]any{"ok": true, "result": map[string]any{
			"StatusCode": 200, "Headers": map[string][]string{"Content-Type": {"application/json"}}, "Body": body,
		}})
	default:
		return errorEnvelope("unknown method"), nil
	}
}

func setWorker(cfg config, key string) {
	worker.Lock()
	defer worker.Unlock()
	if worker.cancel != nil {
		worker.cancel()
		<-worker.done
		worker.cancel = nil
	}
	worker.resetAt.Store(0)
	if cfg.Run {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		worker.cancel, worker.done = cancel, done
		go func() {
			defer close(done)
			cfg.run(ctx, key)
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
