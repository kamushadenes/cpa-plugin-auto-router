# Production rollout runbook

Operator-only: review each step before running it against production. Do not execute this runbook from an automated worker.

## Where production runs

Since 2026-09-29 the production proxy runs in **LXC 139 `cliproxy`** (Proxmox node `pve1`), not on hermes-chloe.

| Item | Value |
|---|---|
| Host | `root@10.9.60.139` (SSH key of hermes-chloe) |
| Service | system unit `cliproxyapi.service`, runs as user `cliproxy` |
| Proxy root | `/opt/cliproxy` (`config.yaml`, `auth/`, `plugins/`) |
| Plugin binary | `/opt/cliproxy/plugins/auto-router-v<version>.so` (exactly one file) |
| Plugin table and secrets | `/opt/cliproxy/plugins/auto-router/` (`models.yaml`, `env`, `api-key`) |
| Endpoint | `http://10.9.60.139:8317/v1` |

`localhost:8317` on hermes-chloe is now only a TCP forwarder (`cliproxy-forward.socket` user unit) to the LXC. `~/cliproxyapi/` on hermes-chloe is the **retired** proxy: its `cliproxyapi.service` user unit is disabled and must stay off, because the OAuth refresh tokens rotate and two proxies with the same credentials invalidate each other. Anything written to `~/cliproxyapi/plugins/` never reaches production.

The TEST instance (`cliproxyapi-test.service`, port 8318, `~/cliproxyapi-test/`) stays on hermes-chloe and is unchanged.

## Deploy

Approved-checkout note: this block assumes the approved artifact checkout at `~/projects/cpa-plugin-auto-router`; the current worktree may differ.

```bash
# 1. Binary: build, then install the versioned plugin file on the LXC. `make install` reads the
#    version from plugin.go, removes every other auto-router*.so, installs
#    plugins/auto-router-v<version>.so, and appends a `# auto-router deploy <sha> v<version>` comment
#    to /opt/cliproxy/config.yaml. The host only swaps a loaded plugin when the selected file path
#    differs, and it only re-reads the plugin set on a config reload, which the watcher triggers on a
#    config.yaml content change; the new file name plus the appended comment supply both. No restart.
#    Pitfall: overwriting the .so in place under the same name, or `touch`ing config.yaml, reloads
#    nothing and leaves the old code running until `systemctl restart cliproxyapi`. The file name
#    carries only the version, so rebuilding the same version reinstalls the same path and keeps the
#    old code loaded: bump the version in plugin.go or run `systemctl restart cliproxyapi`.
make install

# 2. Table (only when it changed)
scp table/models.yaml root@10.9.60.139:/opt/cliproxy/plugins/auto-router/models.yaml
ssh root@10.9.60.139 'chown cliproxy:cliproxy /opt/cliproxy/plugins/auto-router/models.yaml'

# 3. Plugin secret (already in place; only when rotating): single-key env file, 0600, copied file-to-file.
#    The unit reads it via EnvironmentFile=/opt/cliproxy/plugins/auto-router/env, so a rotation needs
#    `ssh root@10.9.60.139 systemctl restart cliproxyapi`.

# 4. Verify
ssh root@10.9.60.139 'journalctl -u cliproxyapi -n 40 --no-pager | grep -i "auto-router"'
#    expect: pluginhost: plugin hot reloaded plugin_id=auto-router active_version=<new> retired_version=<old>
#    (after a restart instead: pluginhost: plugin registered plugin_id=auto-router version=<new>)
#    KEY is a client API key from /opt/cliproxy/config.yaml; the endpoint rejects an unauthenticated
#    request with 401. Read it into the shell by hand; never print it, log it, or commit it.
curl -fsS -H "Authorization: Bearer $KEY" http://10.9.60.139:8317/v1/models | grep -o 'auto-router'
# then send one request with model "auto-router" to http://10.9.60.139:8317/v1/chat/completions

# 5. Weekly table updater: ~/.config/systemd/user/cpa-auto-router-update.service already targets
#    production. It runs the updater against http://127.0.0.1:8317 (the TCP forwarder to the LXC) and
#    writes ~/cliproxyapi/plugins/auto-router/models.yaml, then its ExecStartPost scp's that file to
#    the LXC as .models.yaml.new, installs it as cliproxy:cliproxy 0600, and atomically renames it
#    into place over the live models.yaml. No restart: the plugin's mtime watcher hot-reloads the new
#    table and logs "auto-router table reloaded". A model newly visible in the catalog is
#    admitted by the next run, or recorded in the table's `pending` section with the reason it
#    was not (README, "Model discovery"). table/tiers.yaml only pins a tier or excludes a model.

# Rollback: set plugins.configs.auto-router.enabled: false in /opt/cliproxy/config.yaml on the LXC
# (hot-reload, no restart). To go back to the previous build, install the previous
# plugins/auto-router-v<old>.so (removing the new one) and append another deploy comment line to
# config.yaml so the host re-evaluates the plugin set.
```

## Enabling subscription-first routing

Needs plugin `0.6.0` and a table written by the updater of that version, so models carry `owner` and `open`. Without a subscription listed under `route_policy`, or with an older table, the router behaves as before. Config changes hot-reload; no restart and no downtime.

```bash
# 1. The table carries owners (the weekly service writes it; a count of 0 means the old updater wrote it).
ssh root@10.9.60.139 'grep -c "^    owner:" /opt/cliproxy/plugins/auto-router/models.yaml'
# 2. Provider keys. The OAuth credentials are "codex" (OpenAI) and "claude" (Anthropic). An
#    OpenAI-compatible entry is "openai-compatible-<name>": read the name of the OrcaRouter entry
#    in /opt/cliproxy/config.yaml. A wrong key finds no credential, so the route stays closed.
# 3. Canary: under plugins.configs.auto-router in /opt/cliproxy/config.yaml add only the subscriptions.
#      route_policy:
#        subscriptions: {openai: codex, anthropic: claude}
# 4. Verify: decision lines now carry "route":"subscription" and the provider.
ssh root@10.9.60.139 'journalctl -u cliproxyapi --since "10 min ago" --no-pager | grep -o "\"route\":\"[a-z]*\",\"provider\":\"[a-z-]*\"" | sort | uniq -c'
# 5. After that looks right, add the paid open route under route_policy:
#        open: {owner: orcarouter, provider: openai-compatible-orcarouter, min_gap: 15}
#    An open route is picked only for a lead of min_gap points or more, or when no subscription can serve.
# Rollback: remove route_policy (hot reload) or install the previous plugin file as in Deploy.
```

## Enabling prose refusal on a technical failover alias

Needs plugin `0.7.0` or later, deployed as above and reviewed. Unlike a guarded alias, a technical alias also checks streamed answers: the plugin holds up to 256 bytes of visible text waiting for refusal phrasing, then holds the rest until the stream ends or 4 KiB is held, and asks Jev once. A confirmed refusal moves to the next model in the chain; anything else streams the held answer unchanged.

```bash
# 1. In /opt/cliproxy/config.yaml on the LXC, add `prose_refusal: true` to the alias entry under
#    plugins.configs.auto-router.technical_failover. The config change hot-reloads; no restart.
#    It reuses the same Jev settings as the guarded alias (jev_base_url, jev_endpoint_path,
#    jev_model, jev_api_key_env, jev_timeout_ms): no new endpoint or secret.
# 2. Verify: switches log reason "prose-refusal" or "prose-security-refusal" and the X-Auto-Router header carries
#    "technical-failover;failed_from=[...]"; a Jev failure logs "prose_refusal_unconfirmed" and
#    keeps the answer. The dashboard's Guarded section now lists these aliases with their chain.
ssh root@10.9.60.139 'journalctl -u cliproxyapi --since "1 hour ago" --no-pager | grep -E "prose-refusal|prose-security-refusal|prose_refusal_unconfirmed"'
# Rollback: remove the key or set `prose_refusal: false` (hot-reload).
```

## Enabling prose refusal on a guarded alias

Needs plugin `0.2.3` or later, deployed as above and reviewed. `prose_refusal` only acts on non-streaming requests, so first confirm that the consumer sends `stream: false` for the alias; streaming requests keep the structured-only guard.

`0.2.3` also repairs the structured `content_filter` guard, which matched the plugin's own format names and therefore never fired on this proxy. Both guards now read the entry protocol identifiers the proxy sends (`openai`, `openai-response`). Expect refusal switches on guarded aliases to start appearing in the log after this version is active, on streaming and non-streaming requests alike, even with `prose_refusal` left off. `make smoke` on the build host exercises both guards against a synthetic host before deployment.

```bash
# 1. In /opt/cliproxy/config.yaml on the LXC, add `prose_refusal: true` to the alias entry under
#    plugins.configs.auto-router.refusal_fallback. The config change hot-reloads; no restart.
#    It reuses the existing jev_base_url, jev_endpoint_path, jev_model, jev_api_key_env and
#    jev_timeout_ms: there is no new endpoint or secret. On a refusal phrase match, up to
#    snippet_chars characters of the redacted visible answer go to that Jev endpoint.
# 2. Verify: switches log reason "prose-refusal" or "prose-security-refusal"; Jev failures log "prose_refusal_unconfirmed"
#    and keep the primary answer. A plain refusal whose wording has neither a listed phrase
#    nor a first-person negation never reaches Jev, so it stays on the primary answer too.
ssh root@10.9.60.139 'journalctl -u cliproxyapi --since "1 hour ago" --no-pager | grep -E "prose-refusal|prose-security-refusal|prose_refusal_unconfirmed"'
# Rollback: remove the key or set `prose_refusal: false` (hot-reload).
```
