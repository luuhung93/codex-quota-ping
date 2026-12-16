# Codex Quota Ping

A standalone CLIProxyAPI plugin for selected Codex OAuth accounts. Each enabled account reads quota on startup and once an hour while waiting for the next 18,000-second window. Near the reported `reset_at`, it schedules quota checks at minutes 1 through 5 after reset. After observing a fresh, unused window, it sends one Codex Responses request with the input `hi` and the instruction `Reply with OK.` The first observation establishes a baseline. Rollovers older than five minutes, used windows, and exhausted quotas are skipped.

The plugin calls the existing loopback Management API. CLIProxyAPI resolves the selected credential and the configured proxy for both upstream requests. The plugin uses a management key from the server environment. It does not read credential files or store OAuth tokens. The Responses request uses `store: false`, and it consumes model quota.

## Install through Plugin Store

Add this source to the CLIProxyAPI configuration:

```yaml
plugins:
  enabled: true
  store-sources:
    - "https://raw.githubusercontent.com/luuhung93/codex-quota-ping/main/registry.json"
```

Install **Codex Quota Ping** in the Plugin Store. Published bundles are available for macOS, glibc-based Linux, and Windows on AMD64 and ARM64. Use v0.2.2 or later to open the account controls directly from Management Center.

## Build manually

From the CLIProxyAPI root on macOS ARM64:

```bash
mkdir -p plugins/darwin/arm64
(
  cd examples/plugin/codex-quota-ping/go
  CGO_ENABLED=1 go build -buildmode=c-shared \
    -o ../../../../plugins/darwin/arm64/codex-quota-ping.dylib .
)
```

Linux and FreeBSD use the same source and output `plugins/<GOOS>/<GOARCH>/codex-quota-ping.so`. Windows uses `plugins/windows/<GOARCH>/codex-quota-ping.dll` and a compatible C compiler. Keep the file basename `codex-quota-ping`.

When building from the standalone repository, run the build inside its `go` directory and place the built library in the CLIProxyAPI server's plugin directory.

## Configure the worker

The worker uses the existing server environment variable `MANAGEMENT_PASSWORD`, or `CPA_QUOTA_PING_MANAGEMENT_KEY` if set. If the server only has a hashed YAML management key, give the plugin the corresponding key through its environment and restart CLIProxyAPI. The default management URL is `http://127.0.0.1:8317`, the default model is `gpt-5.6-terra`, and the default state file is `codex-quota-ping/state.json` under the server user’s OS config directory. For a nonstandard port, model, or persistent volume, override these defaults:

```yaml
plugins:
  enabled: true
  dir: plugins
  configs:
    codex-quota-ping:
      enabled: true
      run: false
      management-url: http://127.0.0.1:8317
      model: gpt-5.6-terra
      state-file: "/absolute/private/state/directory/codex-quota-ping.json"
```

Use a model available to the selected Codex accounts that supports reasoning effort `none`. In Management Center, open **Codex Quota Ping** under the plugin menus, or open `/v0/resource/plugins/codex-quota-ping/accounts` on the server. Sign in to the same-origin Management Center with **Remember password** enabled. The plugin page uses that saved session to load the account list automatically. Select the accounts to ping and enable the worker. All new accounts start with Auto Ping off.

The page saves each selection as `account-<auth_index>: "on"` or `"off"` under `plugins.configs.codex-quota-ping`. The old `auth-index` stays selected unless its own switch is set to `"off"`. Set `run: false` to pause every account. The authenticated endpoint `GET /v0/management/plugins/codex-quota-ping/status` reports observed reset times by auth index in UTC.

The state file and its adjacent lock coordinate attempts across reloads and restarts on one machine. Existing single-account state is read on upgrade. The plugin records the window and attempt time before the model request. Each account and window gets at most one attempt, including failed or ambiguous requests. A 10-minute cooldown applies independently to each account even if the reported reset timestamp changes again. Use a single instance unless the instances share one local state file. Keep a backup of the state file before upgrading if you may go back to v0.1.x.
