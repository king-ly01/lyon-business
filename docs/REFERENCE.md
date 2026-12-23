# Lyon Business

Lyon Business 0.16.0 · Go — Linux, macOS and Windows (amd64 / arm64). Download the matching lyon-business-OS-ARCH binary (.exe on Windows) from GitHub Releases and verify SHA256SUMS. Run lyon-business --version before use.

**Usage in Lyon Business 0.16.0**

- Eight wire protocols share one client: `chat`, `responses`, `anthropic`, `gemini`, `azure`, `azure-responses`, `ollama` and `bedrock`, selected with `--api`, the profile's `api` field or `LYON_BUSINESS_API`, or read off the endpoint under `auto`. See [Model protocols and profiles](#model-protocols-and-profiles).
- `--aws-region REGION` is the Bedrock region for one run: the signing region, and the one that names the runtime root when no base URL is given. `--api-version VERSION` does the same for Azure. Both are refused on any other protocol. `--runtime-info` prints the effective protocol plus the non-secret `API version`, `Region` and `Auth` mode when one is in effect (`provider_tuning` in JSON).
- Run `lyon-business --resume ID -p "continue"` to resume a specific session or `lyon-business --continue -p "continue"` to resume the most recently updated one. After an interruption, check which file changes and external actions already took effect to avoid repeating them.
- `--max-read-calls 0` blocks all exploration reads. It does not allow unlimited reads. Omit the flag to use the default limit.
- `--yolo` is an alias for `--auto`: it pre-approves write, shell, web and MCP tools for this process only. Neither flag changes the sandbox.
- When `plan` mode is active, even with `--plan --yolo`, Lyon Business denies `write`, `shell`, `mcp` and `web`. MCP tools can write data, so plan mode blocks all MCP calls. Only `read` follows its usual `allow`, `ask` or `deny` rule. Plan mode does not change the `sandbox` setting.
- `lyon-business --runtime-info --output-format json` shows the local version, model, protocol, shell executor, sandbox, mode and effective permissions. It does not start a session, contact a provider, look up keys or print URLs. If only an API key selects the provider, specify `--model` explicitly.
- Run `lyon-business --list-models --probe` to check availability. Add `--vision` to test **vision instead**: Lyon Business generates a random eight-square PNG in memory, sends no workspace images, and checks the model's answer against the colors. `ok` means an exact match; `mismatch` means the answer was wrong, not necessarily that image input is unsupported. Use `--output-format json` for machine-readable results. Probes may incur charges. Availability and vision results are cached separately for 24 hours (`model-probes.json` and `model-vision-probes.json`).
- `--quality fast|standard|thorough` defaults to `standard`; `--verify auto|game|visual|e2e|code` defaults to `auto`. `--vision-model ID` and `--review-model ID` select model IDs on the current endpoint, not separate profiles or URLs.
- With `-p`, use `--fallback-model a,b` to try model IDs `a` then `b` on the same endpoint. If you omit `--vision-model` and the primary model has a cached vision result of `mismatch`, Lyon Business automatically uses the first fallback with a cached `ok` for visual review. Both results must be current and match the same profile, endpoint and API protocol. Lyon Business runs no additional probes.
- `LYON_MAX_THINK_SECS` limits thinking time to 120 seconds by default. Set it to `0` to disable the limit.
- `LYON_MCP_TOOL_TIMEOUT` sets a global timeout in seconds and overrides each MCP server’s `tool_timeout_secs`. If neither is set, media tools default to 300 seconds and other tools to 120 seconds.
- In `profiles.json`, set `env` for environment variables and `tmpdir` for the temporary directory, globally or per profile.
- Lyon Business stores workspace notes in `.lyon-business/notes.md`. Set `LYON_NO_NOTES=1` to disable them.

**Development build policy (unreleased)**

- **Telemetry** is off by default. Set `LYON_TELEMETRY=1` or `LYON_BUSINESS_TELEMETRY=1` to opt in. Telemetry uses HTTPS only. `LYON_NO_TELEMETRY=1`, `LYON_BUSINESS_NO_TELEMETRY=1`, `DO_NOT_TRACK=1` or `CI=1` overrides either opt-in.
- **Shell isolation:** Windows refuses restricted shell commands; native file operations remain available. Linux requires Landlock ABI >= 3 or `bwrap` for restricted shell commands and refuses them if neither is available. macOS uses sandbox-exec when available. In `--runtime-info` JSON, `sandbox_backend` matches the actual `executor`. `sandbox_assurance` is `DISABLED` for `off`, `UNAVAILABLE` for `unavailable` or an empty backend, and `PARTIAL` otherwise. No level guarantees network isolation.
- **Retries:** `LYON_MAX_RETRIES=0..6` can lower the request retry budget. Go honors any lower client limit. If a shell command times out, Lyon Business does not blindly retry it in the same turn, even with a new `call_id`.
- **Headless verification:** With `-p`, `--strict-verify` returns exit code `0` only if the engine verdict is `PASS`. In the JSON `result`, `ok` still indicates that the turn succeeded, not that verification passed. Read `verification` for the verdict and `tools` for the four outcome counts: `succeeded`, `failed`, `blocked` and `unknown`.
- **Tool budget:** With `--max-tool-calls` of 4 or more (default 256), writable turns get a halfway reminder and pause exploration at 75% without edits. The final two slots protect saving and checking. Budget refusals retain their IDs but cost no execution slots. The ninth refusal stops the turn. In `-p`, a forced stop or unresolved budget refusal exits nonzero with `ok=false` and `stop_reason` of `tool_limit`, `step_limit`, `guard_limit` or `budget_guard`. Finishing on the last allowed call is valid. Resume with `lyon-business -s <ID> -p "continue"`.
- **Streaming output:** With `--output-format stream-json`, match `tool_call` and `tool_result` events by their shared `call_id`. Check `tool_result.status` for the outcome. If it is `unknown`, check whether file changes or external actions already took effect before retrying.

Chromium requires its normal browser sandbox. New hook events: pre_approval (can veto, never grant), tool_error (metadata only). Use grep_search with symbol=true for declarations and references or web_search with site:domain keywords for scoped results.

Lyon Business is an independent tool with its own identity, configuration and session store: configuration lives under `~/.config/lyon-business/`, sessions under `~/.local/share/lyon-business/`, and skills in `<workspace>/.lyon-business/skills`, `<workspace>/.agents/skills`, `~/.config/lyon-business/skills`, `~/.agents/skills`, `~/.codex/skills`, and `~/.claude/skills` (earliest priority wins on duplicate names; `read_file` permits read-only access to global skill directories while Lyon Business never writes to other tools' directories).

## Highlights

### Shell command rules

`permission-rules.json` also accepts `read_file(path)`, `view_image(path)`, `list_dir(path)`, `write_file(path)` and `edit_file(path)` under `deny` or `ask` only. A path covers its descendants; relative paths start at the workspace. Read and image rules are paired, as are write and edit rules (including patch targets). A matching `ask` requires local approval each time. Searches account for protected paths below the search root. These file-tool rules do not restrict independent shell or MCP access.

Use `/permissions check shell git status -sb` or `/permissions check background_run git status` to inspect the ordinary policy without running anything. One-shot prompts, explicit escalation and platform restrictions still apply at launch.

`$XDG_CONFIG_HOME/lyon-business/permission-rules.json` (default `~/.config/lyon-business/permission-rules.json`) is reread for each call. Example:

```json
{
  "allow": ["command_prefix(git status)", "background_run(go test ./...)"],
  "ask": ["command_prefix(git push)"],
  "deny": ["command(git clean -fd)"]
}
```

`command` matches foreground and workflow commands exactly; `background_run` matches background commands exactly. Prefixes match up to 16 leading words across both tools. Prefix allows require simple ASCII words (letters, digits and `._+,/:-`); shell operators and substitutions cancel that allowance. Deny and ask also check segments separated by shell operators. This conservative text check may flag quoted examples and cannot interpret scripts or nested programs. Use the sandbox for isolation. Keep credentials out of rule files.

Denial wins over mandatory review, which wins over allowance, including global auto and session grants. A denied shell capability stays denied. Project `.lyon-business/permission-rules.json` can require review or deny, never grant. Invalid rule files block commands until corrected.

### Execution controls

- **Audit and recovery:** `$XDG_DATA_HOME/lyon-business/sessions/execution-audit/` holds per-attempt JSONL events. Session and operation identifiers are hashed. `unsandboxed_once` and `unsandboxed_session` distinguish the scope. Session authorization sources are `review_unsandboxed_session` (host selection), `session_unsandboxed` (reuse), and `global_auto_unsandboxed` (persistent switch). A failed pre-launch audit blocks execution. Recovered background and subagent records are status evidence, not proof of success. Inspect them with `manage_task` and check artifacts separately.
- **Verification:** `manage_task` action `verify` takes `checks` for a stopped task. Supported kinds include `exit_code`, `file_exists`, `non_empty`, `file_size`, `regex`, `sha256` and `json_field`. Delegates accept `verify`, `timeout_secs` (1–600) and `max_verify_rounds` (0–3). Permission caps can only tighten the parent policy.
- **Linux detached turns:** `lyon-business --detach -p "Explain this module"` starts a single prompt. Use `--list-runs`, `--follow-run ID` or `--cancel-run ID` separately. Detached turns require sandboxing and global auto-approval off.
- **Progress and context:** A successful `update_tasks` emits `tasks_updated` in stream JSON, including `tasks`, `done` and `total`. `--compact-bytes N` sets a byte threshold (0 uses the default). `read_tool_output` takes `output_id`, `offset_line` (1-based) and `limit_lines` (default 80, maximum 200); each reply is limited to 16 KiB.

- **Workflows:** `/workflow run spec.json` reads a workspace file up to 1 MiB. Run, resume and approve respect shell denial, plan mode and read-only policy. When approval is required, review the commands up to the next gate before any node starts. Declining keeps the gate pending.

- **Command approval:** `shell` and `background_run` can request `sandbox_permissions="require_escalated"` with a nonempty `justification`. In `workspace-write`, review the command and reason on the host and press `5` to run it once or `3` to refuse. When the workspace-write backend is unavailable, the local host can also press `6` to approve unsandboxed execution for this session in memory. Global auto-approval can authorize the same fallback. With a working backend, escalation requires one-time review. A headless launch cannot approve it.
- **Shell network policy:** Set `LYON_SHELL_NETWORK=deny` before launch to restrict shell commands and descendants even in `off` mode or after pressing `5` or `6`. Linux amd64/arm64 seccomp blocks socket creation and connections to local Unix services, while allowing private Unix socket pairs. Launch requires `close_range(CLOEXEC)` to exclude extra descriptors and rejects sockets on standard streams. Files and pipes can still exchange data with other processes. macOS uses Seatbelt. Unsupported systems refuse execution. Empty or `allow` keeps existing policy. `shell_network_policy` in `--runtime-info` reports the requested policy. Model and web tool connections are separate.

- **Linux Kernel Landlock LSM Sandbox**: Pure-Go `landlock_create_ruleset` / `landlock_add_rule` / `landlock_restrict_self` isolation with thread-safe self-exec (`__sandbox-exec`) for `shell` and `background_run` — no CGO required. The development policy requires Landlock ABI >= 3 or a `bwrap` fallback. Supports `workspace-write` (default: `/` read-only, `/tmp` & workspace writable), `read-only` (only `/dev/null` writable), and `off`. When neither backend can enforce a restricted mode, the command is refused before launch. There is no automatic retry without isolation.
- **One command without a sandbox (Linux, macOS, Windows):** In the local interactive host's `workspace-write` approval prompt for `shell` or `background_run`, press **5** to launch that command with your user account's filesystem access, including outside the workspace. A background process keeps this access for its lifetime. Required unsandboxed prompts default to denial. Use ↑/↓ and Enter or press a numbered key. Mandatory review and `/permissions once` exclude option 6. If commands are already allowed, type `/permissions once` before requesting the next command. This forces one review, grants nothing and never replays a failed command. Deny, plan and read-only restrictions still apply. Delegates, parked turns, peer requests and non-interactive runs cannot select 5.
- **Native Terminal UX**: In the development build, `lyon-business` defaults to `lyon-business alternate` in a real interactive terminal (TTY). This full-screen view matches the Rust UI: an `EDGE` banner, a `›` input box at the bottom, and a status line showing the model, mode, reasoning effort, working directory, and sandbox status. Use `lyon-business inline` to preserve native terminal scrollback. Piped output and `-p` output never enter full-screen mode. The UI folds throttled thinking streams cleanly, supports subsequence `/` completion (`/mdl` -> `/models `) with `TakesArg` Tab spacing, `↑`/`↓` + `Enter` interactive menus and anti-mispress approval prompts (letters move cursor, `Enter` confirms), full `Esc`/`Ctrl+C` screen & SGR cleanup, and normalized bracketed paste (`1 MiB` cap).
- **OpenAI-Compatible Streaming**: Supports both Chat Completions (`/chat/completions`) and Responses API (`/responses`) over SSE (handling `\n`, `\r\n`, standalone `\r`, UTF-8 BOM, and HTTP 200 `"error": null` vs error payloads), automatic endpoint suffix normalization, `/v1/models` 404 fallback, and clear quota/restriction diagnostics. Transient failures (`429`/`502`/`503`/`504` responses and transport errors) retry up to 6 times with capped exponential backoff (`0.5s`, `1s`, `2s`, `4s`, `8s`, `16s`, up to 7 attempts in total). A `Retry-After` header with delta-seconds or an HTTP date is honored up to `30s` when it exceeds the computed delay. Quota errors never retry, and `Ctrl+C` cancels a pending retry immediately.
- **Persistent Model Cache & Selection Memory**: Model listings are cached per endpoint and credential in `$XDG_CONFIG_HOME/lyon-business/model-cache.json`. A successful nonempty listing replaces the snapshot; errors and empty responses keep the last valid list. A discovered `/v1` path applies to subsequent requests. `profiles.json` remembers `last_profile` and `last_model` across restarts (`CLI flags > Profile > Env`). `/models` opens on the cache (no network round trip while it is current), `/models refresh` re-lists every configured profile — deduplicated by endpoint and credential — in the foreground within a `15s` budget split evenly across endpoints and prints `Refreshed model cache: N provider(s), M models` (`Ctrl+C` cancels it), and an endpoint without a cache entry is listed live before the picker opens. Stale cache entries refresh silently in the background (`LYON_BUSINESS_NO_BG_REFRESH=1` disables it).
- **Model routing**: `--profile P -m M` binds the full ID to `P`. `-m P/M` and `/models P/M` first check for a literal ID containing `/`; `@P/M` forces a profile. An exact ID prefers the current account; if only other accounts match and the result is ambiguous, qualify the ID. Switching remembers `last_profile` and `last_model`; `/models default` also changes the default. With no explicit `api`, the final ID selects Responses for GPT-5/6, o3/o4 and Codex, otherwise Chat. `--list-models --output-format json` reports `profile`, `model`, `display`, `key`, `api`, `current`, `default` and `base_url` (origin only).
- **Cross-Provider Model Picker & Live Runtime Switching**: `/models` (`/model`) lists the active endpoint's cached models first, then the cached models of every other configured profile as `<profile>/<model>` (provider · base URL with any embedded credentials removed), plus *Refresh model cache* and *Custom input*. Picking another provider's model — or `/models <profile>/<model>`, or a bare `/models <model>` that only another configured profile serves — switches the active profile, its client and the model together, so the very next request goes to the endpoint that owns the model. The switch applies to the next model call, including the next step of a multi-step turn, auto-compaction, and `delegate` children created after it, and it is safe under `go test -race`. Session history, background tasks, and the session id stay intact; `profiles.json` records the last selection separately from the configured default, and the session's `index.json` model is updated. `Ctrl+C` aborts a slow or retrying live discovery and keeps the current model.
- **ReAct Agent Engine (`MaxSteps = 128`, `MaxTurnToolCalls = 256`)**:
  - **Files & Patches**: `read_file` (text, or multimodal images — `.png`, `.jpg`, `.jpeg`, `.webp`, `.gif` up to 4 MiB, verified by magic bytes), `write_file`, `edit_file`, `apply_patch` (Codex-style and unified diffs with atomic rollback), `list_dir`, `find_files`, `grep_search`
  - **Shell & Background Tasks**: `shell` (Linux Landlock sandbox, full pipe drain-to-EOF with `[output truncated: …]` header on oversized output, and process-group `SIGKILL` on timeout/cancel), `background_run` (at most 16 concurrent tasks + 32-entry completed history cap + session binding), `manage_task`
  - **Loop Circuit Breaker**: Injects a steering correction notice after 3 identical failing tool calls or 4 consecutive failing steps in a turn, and aborts cleanly at 5 identical failures or 8 consecutive failing steps to avoid infinite loops.
  - **Web**: `web_fetch` (HTTPS + SSRF protection) and `web_search` (multi-source automatic fallback; optional `TAVILY_API_KEY`, `BRAVE_API_KEY`, `SEARXNG_URL`)
  - **Planning, Memory & Skills**: `ask_question`, `update_tasks`, `read_tasks`, `load_skill`, `remember`, `recall_memory`
  - **Sub-Agents, Custom Agents & Concurrency**: `delegate` (`task` alias) supporting read-only exploration, isolated `git worktree` execution, and named `.lyon-business/agents/*.md` agents, plus concurrent read-only tool batches within a step
  - **Extensions**: MCP stdio JSON-RPC 2.0 client plus Streamable HTTP transport (`url`, `bearer_env`, `headers`; JSON and SSE responses, HTTPS or loopback HTTP only, `Mcp-Session-Id` resumption, credentials never forwarded across redirects), multimodal image outputs, `pre_tool` / `post_tool` hooks (`hooks.json`), custom agents (`agents/*.md`), and `SKILL.md` discovery
- **3-Scope Permissions, Workspace Trust & 12 Languages**:
  - `Session > CLI > Global Deny > Project > Global > Default` capability precedence (`read`, `write`, `shell`, `web`, `mcp`) and strictness-preserving `Sandbox` policy (`Session > CLI > Stricter(Global, Project)`), plus read-only `plan` mode.
  - `/trust`: only workspaces listed in `trusted.json` may let project settings relax permissions; everywhere else project settings can only tighten them. An explicit global `deny` is a floor that no project setting lowers, and a project sandbox setting can only be stricter than the global one.
  - **Global auto-approve** is off by default. `/mode auto` does not enable it. In `/permissions`, enter **Project**, **Global** or **Session**. The first row shows **[OFF] Global auto-approve** or **[ON] Global auto-approve**. From `read`, press ↑ then Enter to choose OFF or ON with the arrows and confirm with Enter. The current value is preselected; Esc cancels. This switch applies across all projects. Press ↑ twice from `read` to reach `sandbox`. The top-level shortcut (↑ then Enter from Project) immediately sets the opposite of the displayed state.
  - `/permissions global on` approves ordinary capability prompts (including shell and MCP), even in untrusted workspaces. It does not grant workspace trust, override `deny`, relax plan mode or bypass mandatory command/file review. It can allow unsandboxed local shell launches when the workspace-write backend is unavailable. `/permissions global off` restores normal prompting. Delegates cannot inherit unsandboxed approvals. It does not cancel actions already approved. Use `/permissions global status` to check. Only the user-level `auto-approve` file is updated; permission rules stay intact. Only a regular file containing exactly `on` followed by one LF enables it. Missing, unreadable, symlinked or malformed files count as off.
  - Fail-closed: an unreadable or malformed `permissions.json` (global or project) stops Lyon Business before the prompt with `error: initialize permissions: …` and exit code `1`, rather than running with unknown rules.
  - On Windows, Lyon Business drops inherited backup and restore privileges at startup. Policy reads honor deny ACLs even in elevated SSH sessions. New policy, trust and auto-approval files receive a protected ACL at creation, before the first write, granting access to the current user, SYSTEM and Administrators.
  - Built-in UI and model language switching across 12 languages (`zh-CN`, `zh-TW`, `en`, `ja`, `ko`, `es`, `fr`, `de`, `pt`, `ru`, `ar`, `hi`).
- **Automatic Context Compaction**: `EstimateTokens` estimates the prompt before every step (Han, Hiragana, Katakana, and Hangul runes count as one token, every other rune as a quarter, plus 1000 per image). A history compacts once it exceeds either default budget — `196,608` estimated tokens or `786,432` bytes of message content — and the older messages are summarized by the model first. If the summarizer fails or returns nothing, the oldest bulky tool outputs are pruned (`[pruned earlier tool output …]`) until the history fits, and a deterministic summary is used only when pruning cannot get there. Single tool outputs are trimmed head/tail to `24,000` characters.
- **Multi-Terminal Live Session Sharing**: When opening a session, Lyon Business claims or attaches to `$XDG_DATA_HOME/lyon-business/runtime/sessions/<id>.json` (`0700`/`0600` + `flock` election, loopback `127.0.0.1` HTTP/SSE protected by a 256-bit random Bearer token). Additional terminals opening the same session automatically attach to stream thinking, text, tool progress, and interactive approval/question dialogs in real time; any peer can send messages, approve/deny first (canceling peer prompts), or cancel turns, and a peer automatically takes over as host when the original host exits.
- **Session Replay & Crash-Safe Tool WAL**: Persists `lyon_thinking` (stripped cleanly before sending requests to any model API) and renders full reasoning, tool calls with arguments, and output previews when reopening via `--resume`, `--continue`, or `/resume`. Every tool call is journaled to `<session>.wal.jsonl` and repaired on crash (`Recovered from interrupted session: …`) alongside `syscall.Flock` serialization on `$XDG_DATA_HOME/lyon-business/sessions/`. `-c`/`--continue` always resumes the most recently updated session regardless of `pinned.json`.

## Build

Requires Go 1.24+ (example for Linux):

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/lyon-business ./cmd/lyon-business
install -m 0755 bin/lyon-business ~/.local/bin/lyon-business
```

## Usage

For Orca Chat, use the [bundled Lyon ACP adapter](../extras/orca/README.md). Set an unused Grok launch command to `/absolute/node /absolute/lyon-acp.mjs /absolute/lyon-business`. The adapter reads the configured CLI model. This build accepts `--prompt-stdin` for one UTF-8 prompt up to 4 MiB; `--legacy-argv` on the adapter is required for v0.14.0 and exposes prompts in process arguments.

Windows preview: `/permissions trial <command>` in a private interactive terminal requests a one-time AppContainer run in a disposable snapshot. Metadata and common credential files are excluded. Links, unsupported files and unavailable isolation prevent launch. Changes are discarded. The trial uses an AppContainer without network capabilities even when the ordinary shell permits network access. It preserves pending `/permissions once` requests. Ordinary restricted shell commands still refuse to run on Windows.

Snapshot preparation and the approval handshake share a two-minute deadline. The worker checks for cancellation between entries and file chunks; a blocked filesystem call can delay cancellation. It skips `.lyon-business-tmp` and refuses reparse points, including some cloud placeholders. Use Ctrl+C to cancel. Forcibly terminating the worker can leave a snapshot and AppContainer profile behind.

```bash
# Interactive mode
lyon-business

# Headless single-shot mode
lyon-business -p "Inspect go.mod and summarize dependencies" --auto

# Choose verification and helper models on the same endpoint
lyon-business -p "Check the game menu" --quality thorough --verify game --vision-model vendor/vision --review-model vendor/reviewer

# Start in read-only plan mode or custom Landlock sandbox
lyon-business --plan
lyon-business --sandbox read-only

# Auto-approve write_file, edit_file and apply_patch only; deny, plan and read-only still apply
lyon-business --mode accept-edits

# Show version or help
lyon-business --version
lyon-business --help

# Pin a native protocol for one run over the active profile
lyon-business --api anthropic -p "Summarize the session store"
lyon-business --api bedrock --model anthropic.claude-3-5-sonnet-20241022-v2:0 --aws-region eu-west-1 -p "hi"

# Report the protocol, region and auth mode a run would use, offline
lyon-business --runtime-info
lyon-business --profile bed --runtime-info --output-format json
```

### Model protocols and profiles

**Selectors.** `--api` takes `chat`, `responses`, `anthropic`, `gemini`, `azure`, `azure-responses`, `ollama`, `bedrock` or `auto` (any case). Precedence for one request is `--api` > the profile's saved `api` > `LYON_BUSINESS_API` (only for a profile that saves none) > `auto`. Under `auto` the endpoint decides, by parsed host labels and path segments rather than substrings: exact `api.anthropic.com` → `anthropic`; `generativelanguage.googleapis.com` → `gemini` unless the path is `/v1beta/openai`; exact `bedrock-runtime.<region>.amazonaws.com[.cn]` → `bedrock`; loopback on port `11434` at the root or `/api[/chat|/tags]` → `ollama`; `*.openai.azure.com`, `*.cognitiveservices.azure.com` or `*.services.ai.azure.com` → `azure-responses` for a copied `/openai/responses` or `/openai/v1/responses` route, `azure` for `/openai/deployments/...`, otherwise the OpenAI Responses model family decides; everything else is `responses` for gpt-5/gpt-6/o3/o4/codex IDs and `chat` otherwise. A model name never selects a native family, so `claude-*` behind an OpenAI-compatible gateway stays `chat`. An explicit `chat` or `responses` wins even on a native host.

**Endpoints.** A native selector without a base URL takes its preset root: `https://api.anthropic.com/v1`, `https://generativelanguage.googleapis.com/v1beta`, `http://127.0.0.1:11434`. Azure has no default and needs the resource URL; Bedrock has no fixed root: `--aws-region`, else the ambient region (`LYON_BUSINESS_AWS_REGION`, `AWS_REGION`, `AWS_DEFAULT_REGION`), names `https://bedrock-runtime.<region>.amazonaws.com`, `.amazonaws.com.cn` for `cn-` regions, and nothing is derived without one. Pasted routes are accepted and stripped: `/v1/messages`, `/chat/completions`, `/responses`, `/models`, `/api/chat`, `/model/<id>/converse-stream` and `/converse-stream` resolve to the root they were copied from. A native credential never travels over plain `http` except to loopback. Every native route is checked before anything is saved or sent: no userinfo, query, fragment or backslashes.

**Profile fields.** `profiles.json` entries carry `name`, `provider`, `base_url`, `model`, `api` and `api_key_env`, plus optional tuning that only its own protocol reads and nothing sends generically:

| Field | Protocols | Meaning |
| --- | --- | --- |
| `api_version` | `azure`, `azure-responses` | Deployment API version (`YYYY-MM-DD`, optional `-preview`); `LYON_BUSINESS_API_VERSION` or `--api-version` fills an absent value. |
| `auth` | Azure, Bedrock | `api-key` (default), `bearer` or `sigv4`. Azure bearer sends the key as `Authorization: Bearer`; Bedrock bearer and SigV4 are described below. |
| `region` | `bedrock` | Signing region, validated as `[a-z]{2}(-[a-z0-9]+)+-[0-9]+`. |
| `max_tokens` | `anthropic`, `gemini`, `bedrock` | Output cap, 1..1048576. |
| `prompt_cache` | `anthropic`, `bedrock` | Default off; adds one cache marker when on. |
| `num_ctx`, `keep_alive` | `ollama` | Context size (1..2147483647) and keep-alive (`0`, `-1`, or a positive integer with optional `s`/`m`/`h`). |

A saved field the profile's own protocol cannot honor (a `region` on `anthropic`, `num_ctx` on `chat`, ...) is refused with `invalid provider option` before any request. A transient `--api` switch ignores tuning the other protocols saved, but a credential family mismatch is refused rather than retried with another auth mode. Reasoning effort is off unless configured; `low/medium/high/max` map to 1024/4096/8192/16384 thinking tokens on the protocols that define them, and Bedrock sends `additionalModelRequestFields.thinking` only to Claude IDs.

**Bedrock.** Requests are `POST /model/<encoded model id>/converse-stream` with `Accept: application/vnd.amazon.eventstream`; the model — ID, inference profile ID or ARN, slash included — rides the path, never the body. Auth precedence with no `auth` saved: the profile's resolved key (sent as a Bearer API key), then `AWS_BEARER_TOKEN_BEDROCK`, then the SigV4 pair `AWS_ACCESS_KEY_ID` + `AWS_SECRET_ACCESS_KEY` (+ optional `AWS_SESSION_TOKEN`) on the official runtime. Explicit `auth: "sigv4"` ignores the bearer and refuses a bound key; explicit `auth: "bearer"` needs the key or the bearer variable and sends only `Authorization`. A custom host (proxy, gateway) needs a bound key, or saved `sigv4` plus `region` and the exact base URL; ambient AWS secrets never leave to an unofficial host. Region precedence is `--aws-region` > profile `region` > `LYON_BUSINESS_AWS_REGION` > `AWS_REGION` > `AWS_DEFAULT_REGION` > the regional host itself; a configured region that contradicts the regional host is refused (`the endpoint is the us-east-1 runtime but the configured region is eu-west-1`). SigV4 signs `bedrock` (never `bedrock-runtime`) with a fresh `X-Amz-Date` for every attempt, retries included; the clock is injected. `--list-models` reads `GET /foundation-models` on the control plane (`bedrock.<region>.amazonaws.com`) with the same auth, skipping retired and deprecated models. Thinking and redacted reasoning blocks are replayed verbatim on the next turn, bound to the credential that produced them, so switching keys or regions starts a fresh continuation rather than re-signing with another secret.

**Ollama.** `num_ctx` and `keep_alive` ride `options`; a loopback root may omit the key, a remote host requires an explicit bearer key and `https`.

**Direct mode.** Without a saved profile, `LYON_BUSINESS_BASE_URL` + `LYON_BUSINESS_MODEL` (+ `LYON_BUSINESS_API`, `LYON_BUSINESS_API_KEY`) select a compatible endpoint; an explicit native selector never inherits the OpenAI base or key and takes its own root. `OPENAI_API_KEY`, `DEEPSEEK_API_KEY` or `OPENROUTER_API_KEY` alone infer their provider only for compatible traffic; no AWS variable ever infers a provider. Order for every run: CLI flags > the selected saved profile > environment.

**Lists and probes.** `/models` opens on the offline cache; `--list-models` is offline unless `--probe` is given, and probes (availability, vision) are real billable requests. Azure has no listing and says so without any HTTP.

### Environment Variables (Optional)

- `LYON_BUSINESS_BASE_URL`, `LYON_BUSINESS_MODEL`, `LYON_BUSINESS_API` (one of the eight labels or `auto`), `LYON_BUSINESS_API_KEY`
- Protocol tuning read only by its family: `LYON_BUSINESS_API_VERSION` (Azure), `LYON_BUSINESS_AWS_REGION` (Bedrock; `AWS_REGION` and `AWS_DEFAULT_REGION` follow)
- Bedrock credentials: `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN` (SigV4), `AWS_BEARER_TOKEN_BEDROCK` (Bearer API key)
- Installers only: `LYON_BUSINESS_RELEASE_BASE` (release repository root, default GitHub), `LYON_BUSINESS_VERSION`, `LYON_BUSINESS_INSTALL_DIR`. The installer never reads `LYON_BUSINESS_BASE_URL`.
- Standard provider fallbacks: `OPENAI_API_KEY`, `DEEPSEEK_API_KEY`, `OPENROUTER_API_KEY`
- Optional search backends: `TAVILY_API_KEY`, `BRAVE_API_KEY`, `SEARXNG_URL`

### Game verification

For `--verify game`, test both entry points with real game assets, not placeholders. Exercise the controls from each entry point and inspect the original screenshots of the menu and gameplay. Logs, DOM checks and screenshot paths alone are not enough for `PASS`.

The optional [visual MCP server](../extras/visual-mcp/README.md) can help you interact with the game and inspect screenshots. MCP itself does not grant `PASS`.

## Interactive Slash Commands

| Command | Description |
| --- | --- |
| `/help` (`/?`) | Show available commands |
| `/connect` | Configure provider connection (`OpenAI`, `DeepSeek`, `OpenRouter`, `Ollama (OpenAI-compatible /v1)`, `Anthropic Messages`, `Google Gemini`, `Azure OpenAI Chat`, `Azure OpenAI Responses`, `Ollama (Native)`, `Amazon Bedrock`, `Custom`). Bedrock asks for the AWS region first and derives the runtime root from it; its key prompt is optional (blank signs with the AWS pair from the environment). |
| `/models [refresh \| <profile>/<model> \| <model>]` (`/model`) | Open the model picker over the persistent model cache: the active endpoint's models first, then every other configured profile's models as `<profile>/<model>`, plus *Refresh model cache* and *Custom input*. `refresh` re-lists all configured endpoints in the foreground; `<profile>/<model>` switches profile, client and model together; a bare `<model>` that another configured profile serves moves the session there, otherwise the active profile switches model. The switch applies to the next model call, keeps session history, background tasks, and the session id, and updates `profiles.json` and the session's `index.json` model. Stale cache entries are refreshed silently in the background (`LYON_BUSINESS_NO_BG_REFRESH=1` disables it); `Ctrl+C` aborts a slow or retrying live discovery or refresh and keeps the current model. |
| `/permissions` (`/perm`) | Edit `Project`, `Global`, or `Session` permissions and Landlock `sandbox` mode |
| `/permissions once` | Prompt for the next local `shell` or `background_run` even under automatic approval |
| `/permissions mode [plan\|read-only\|auto\|full-access\|reset]` | Inspect or change this session only. Auto approves ordinary reads, writes and shell within the workspace. Full access can disable file isolation and approve all tools after a separate local `confirm`. Explicit restrictions still apply. |
| `/permissions once cancel` | Clear a pending review request. Switching sessions also clears it. |
| `/add-dir PATH @docs` | Attach a directory for `read_file` and `view_image` as `@docs/file`. This grants no shell or write access. |
| `/add-dir remove @docs` or `/add-dir clear` | Remove one or all attachments for future calls. |
| `/permissions global on\|off\|status` | Enable, disable or check persistent automatic approval across projects |
| `/trust [allow\|revoke]` | Show workspace trust status, grant trust, or revoke it |
| `/language` (`/lang`) | Switch UI and assistant language (12 languages) |
| `/mode` | Switch between `auto`, `accept-edits` and `plan`. A configured or command-line plan restriction remains in force. |
| `/cd <dir>` | Change workspace directory and reload permissions/hooks/agents/skills (skips MCP restart when effective `.mcp.json` fingerprint is unchanged) |
| `/mcps` (`/mcp`) | Inspect MCP servers (state, transport, URL with any embedded `user:password` removed), view MCP tools, or reload servers |
| `/hooks` | View or reload `pre_tool` / `post_tool` hooks (`hooks.json`) |
| `/agents` | Inspect custom agents and persistent scheduler settings (`agent-scheduler.json`) |
| `/agents schedule auto` | Start at 4 slots, scale to 16; alternatives: `eco` (2), `balanced` (4), `performance` (8), `turbo` (16), `manual N` (1–128). HTTP 429 reduces concurrency temporarily. On Linux, low available memory also limits automatic concurrency. |
| `/agents schedule tasks N` | Set batch size (alias `batch`, default 64, range 1–512). |
| Read-only reuse | Identical successful read-only delegates can be reused within a turn. A non-delegation tool invalidates reuse. Failed worktrees keep their files without automatic staging or commit. |
| `/agents schedule requests N` | Per-turn model HTTP attempts shared by parent and children, retries included (default 512). |
| `/agents schedule tokens N` | Shared reported usage tokens per turn (default 0 = unlimited). In-flight responses can exceed the limit. |
| `/agents model status` | Set role models with `/agents model explore ID`, `core ID` or `audit ID` on the current endpoint. IDs may include spaces; use `inherit` to reset. |
| `/plugins` | Overview and reload all Lyon Business native extensions |
| `/swarm [goal]` | Launch structured multi-agent coordinator turn |
| `/memory [query]` | List or search persistent project memories (`.lyon-business/memory.json`) |
| `/remember [key content]` | Save or update a project memory entry |
| `/forget [key]` | Delete a project memory entry |
| `/undo` / `/redo` | Undo or redo the previous turn's messages and tracked file changes |
| `/fork [title]` | Fork the current session into a new session |
| `/pin [item]` / `/unpin [item]` | Pin or unpin models or custom items (`pinned.json`) |
| `/export [path]` | Export the current session transcript to Markdown |
| `/worktrees [prune]` | List or prune `git worktree` checkouts |
| `/update [apply]` | Check GitHub Releases and verify SHA-256 to self-update non-blockingly in the background (manual only; falls back to GNOME `gsettings` `org.gnome.system.proxy` when `HTTPS_PROXY`/`HTTP_PROXY`/`ALL_PROXY` env vars are unset) |
| `/new` | Start a new session |
| `/resume` | Resume a saved session (replaying interrupted tool calls from its WAL) |
| `/sessions` | List saved sessions |
| `/compact` | Compact session conversation context (also triggered automatically near the token budget) |
| `/diff` | Show workspace `git diff` summary |
| `/tasks` | Inspect or kill background tasks |
| `/skills` | List discovered project and global skills |
| `/clear` | Clear terminal screen and redraw banner |
| `/status` | Show active provider, model, sandbox, permissions, workspace trust, extensions, and session status |
| `/exit` (`/quit`, `/q`) | Exit Lyon Business cleanly |

## Configuration & Storage

- Global config & keys (`0700`/`0600`): `$XDG_CONFIG_HOME/lyon-business/` (`profiles.json`, `keys/<name>.key`, `model-cache.json` with its `.model-cache.lock`, `permissions.json`, `auto-approve`, `trusted.json`, `language`, `mcp.json`, `hooks.json`, `pinned.json`, `agents/`, `skills/`)
- Session history & runtime sharing: `$XDG_DATA_HOME/lyon-business/sessions/` (`index.json`, `<id>.jsonl` transcripts, `<id>.wal.jsonl` tool journals, `.lock` session index lock) and `$XDG_DATA_HOME/lyon-business/runtime/sessions/` (`<id>.json` loopback descriptors, `<id>.lock`), guarded by `syscall.Flock`
- Project config: `<workspace>/.lyon-business/` (`permissions.json`, `mcp.json`, `hooks.json`, `agents/`, `skills/`, `memory.json`)

## Verification

```bash
gofmt -l .
go vet ./...
CGO_ENABLED=0 go test ./...
go test -race ./...
```
