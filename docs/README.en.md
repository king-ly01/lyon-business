<h1 align="center">Lyon Business</h1>

<p align="center">
  <a href="https://github.com/king-ly01/lyon-business/stargazers"><img src="https://img.shields.io/github/stars/king-ly01/lyon-business?style=flat&amp;color=08C" alt="GitHub stars" /></a>
  <a href="https://github.com/king-ly01/lyon-business/releases/latest"><img src="https://img.shields.io/github/v/release/king-ly01/lyon-business?label=latest&amp;color=08C" alt="Latest release" /></a>
  <img src="https://img.shields.io/badge/license-unspecified-lightgrey" alt="License unspecified" />
  <img src="https://img.shields.io/badge/macOS%20%7C%20Windows%20%7C%20Linux-4493F8" alt="macOS | Windows | Linux" />
  <img src="https://img.shields.io/badge/Go-Native-292929?logo=go&amp;logoColor=white" alt="Go Native" />
</p>

<p align="center"><sub><a href="../README.md">中文</a> · English · <a href="REFERENCE.md">Full reference</a></sub></p>

<h2 align="center">From reading code to verifying a fix, right in your terminal.</h2>

<p align="center">Lyon Business is a multi-model AI coding CLI built for everyday terminal work, with fast native Go startup and no extra language runtime.<br />Its AGY / Codex-style agent loop plans, acts and verifies changes under local permission rules.</p>

## One-line install

**Windows · PowerShell 5.1+ / pwsh**

```powershell
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; irm https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.ps1 | iex
```

**Linux · macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.sh | sh
```

The installers check downloads from [GitHub Releases](https://github.com/king-ly01/lyon-business/releases) against `SHA256SUMS`. Windows installs to `%USERPROFILE%\.local\bin` and updates your user PATH. On Linux and macOS, add `~/.local/bin` to PATH if prompted.

**HarmonyOS PC · Linux musl (Alpine and similar)**: `lyon-business-linux-amd64` and `lyon-business-linux-arm64` are pure-static builds (`CGO_ENABLED=0`) with zero glibc dependency, so they run unchanged on Alpine, Nix and HarmonyOS PC. The installer accepts `HarmonyOS` / `OpenHarmony` / `OHOS` from `uname -s` and selects the Linux asset automatically; no extra flags needed.

<details>
<summary>Mirrors, proxies, pinned versions and source builds</summary>

The default is `latest`. For a pinned install, substitute a published tag below. Set `LYON_BUSINESS_INSTALL_DIR` to change the destination.

```sh
curl -fsSL https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.sh | LYON_BUSINESS_VERSION=v0.14.0 sh
```

```powershell
$env:LYON_BUSINESS_VERSION = 'v0.14.0'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; irm https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.ps1 | iex
```

The installer fetches a raw `lyon-business-OS-ARCH` executable (`.exe` on Windows). Set `LYON_BUSINESS_RELEASE_BASE` to a trusted HTTPS repository root. The installer appends `/releases/...` and reads no other source variable: `LYON_BUSINESS_BASE_URL` selects the CLI's model endpoint and plays no part in downloads. Local tests may use `http://localhost` or `http://127.0.0.1`. Checksums from the same source verify integrity, not publisher identity. The bootstrap script still comes from GitHub; configure proxies in the download client.

Build from source with Go 1.24+:

```sh
git clone https://github.com/king-ly01/lyon-business.git
cd lyon-business
go build -trimpath ./cmd/lyon-business
```

</details>

## 30-second quick start

1. Run `lyon-business` in your project directory.
2. Enter `/connect` and choose a provider, endpoint, credentials and model.
3. Enter `/doctor` to inspect the workspace, permissions and sandbox. Try **“Find the test entry points and tell me which commands you would run first.”**

## Core features

These features describe the current source. Check `lyon-business --help` and `/help` for your release. The right column shows sample commands and workflows.

<table>
<tr>
<td width="50%" valign="middle">

### Switch models mid-task

Connect a local or hosted model with `/connect`. Switch with `/models` while work is underway. The current request finishes on its original model; the next uses your selection.

</td>
<td width="50%" valign="middle">

```text
/connect
/models
/models refresh
```

</td>
</tr>
<tr>
<td width="50%" valign="middle">

### Eight protocols, one client

The OpenAI-compatible `chat` and `responses` wires plus native `anthropic`, `gemini`, `azure`, `azure-responses`, `ollama` and `bedrock`, chosen with `--api` or detected from the endpoint. Bedrock signs with AWS SigV4 or a Bearer API key: the region comes from `--aws-region`, then the profile, then `LYON_BUSINESS_AWS_REGION` / `AWS_REGION`, and names the runtime root; every retry is signed afresh and thinking signatures replay verbatim, bound to the credential that produced them. Details in the [full reference](REFERENCE.md#model-protocols-and-profiles).

</td>
<td width="50%" valign="middle">

```text
lyon-business --api bedrock \
  --model anthropic.claude-3-5-sonnet-20241022-v2:0 \
  --aws-region eu-west-1 -p "hi"

lyon-business --runtime-info
Protocol: bedrock
Region: eu-west-1
Auth: sigv4
```

</td>
</tr>
<tr>
<td width="50%" valign="middle">

### Track progress through a turn

`update_tasks` shows progress at the bottom of the terminal. Resume restores the last successful checklist. If the agent hands work back too soon after reading code, Lyon Business nudges it to continue. Repeated failures get targeted recovery hints.

</td>
<td width="50%" valign="middle">

```text
[x] Read failure log
[>] Fix parser
[ ] Rerun tests
```

</td>
</tr>
<tr>
<td width="50%" valign="middle">

### Page through long output

See the edges and key errors first. Lyon Business masks common secrets and stores a private copy (Unix: `0700` directories, `0600` files). Page through it with `read_tool_output`. Set the threshold with `--compact-bytes`. If mid-turn compaction fails, a local summary preserves task and error details.

</td>
<td width="50%" valign="middle">

```text
read_tool_output
  output_id   = …
  offset_line = 120
  limit_lines = 40
```

</td>
</tr>
<tr>
<td width="50%" valign="middle">

### Subagents and background work

Use `delegate` for subagents and `background_run` for commands. The `verify` action of `manage_task` validates a stopped task’s results using structured `checks` assertions such as `file_exists`, `json_field`, `regex`, and `sha256`. On Linux, a single prompt can outlive the terminal.

</td>
<td width="50%" valign="middle">

```text
lyon-business --detach -p "Explain recursion"
lyon-business --list-runs
lyon-business --follow-run <ID>
lyon-business --cancel-run <ID>
```

</td>
</tr>
<tr>
<td width="50%" valign="middle">

### Control command execution

Linux uses Landlock and macOS uses Seatbelt. On Windows, `/permissions trial` uses an AppContainer copy. When Shell isolation is unavailable, choose with ↑↓ + Enter. AGY-style `/permissions global on` persists across projects and can allow unsandboxed commands. A failed pre-execution audit write blocks launch.

</td>
<td width="50%" valign="middle">

```text
5. Run once unsandboxed
6. Allow unsandboxed this session
3. Deny (Esc)
/permissions global off
```

</td>
</tr>
<tr>
<td width="50%" valign="middle">

### Orca, diagnostics and updates

Use the [ACP bridge](../extras/orca/README.md) in Orca Chat. `extras/orca/lyon-acp.mjs` needs Node.js 22+. `--doctor` and `/doctor` share diagnostics. `/update apply` verifies the download before replacing the CLI. Restart to use it.

</td>
<td width="50%" valign="middle">

```text
lyon-business --doctor

/doctor
/update
/update apply
```

</td>
</tr>
</table>

## Supported model providers

<p><kbd>OpenAI</kbd> &nbsp; <kbd>DeepSeek</kbd> &nbsp; <kbd>OpenRouter</kbd> &nbsp; <kbd>Ollama</kbd> &nbsp; <kbd>Any OpenAI-compatible API</kbd></p>

## From the terminal to automation

Start with `lyon-business --plan` to explore a repository. In an interactive session, preview a rule with `/permissions check shell git status` and inspect the session preset with `/permissions mode`. Use `permission-rules.json` to require review or deny command prefixes and file paths. `/add-dir PATH @docs` grants read access only. Delegate read-only exploration or work in a separate Git worktree; tune concurrency with `/agents schedule auto`. Set permission limits, a timeout and `verify` assertions on `delegate`. Use `max_verify_rounds` to bound repairs.

```sh
lyon-business --runtime-info --output-format json
lyon-business -p "Run existing tests and explain failures" --verify code --strict-verify --output-format stream-json
```

Configure permissions before a headless run. Read progress from `tasks_updated`, pair tool events by `call_id` and check side effects before retrying an `unknown` result. Strict verification requires `PASS`; a zero exit code from a command alone does not establish that the artifact is correct. After an interruption, inspect the journal and workspace before continuing with `--resume ID`.

## Essential slash commands

| Command | Purpose |
| --- | --- |
| `/connect` · `/models` | Add a connection or switch models |
| `/doctor` · `/status` | Check the environment or inspect current state |
| `/permissions` · `/permissions once` | Manage rules or prompt for the next eligible command |
| `/resume` · `/diff` | Resume work or inspect workspace changes |
| `/update` · `/update apply` | Check for or install an update |
| `/help` | Browse commands and aliases |

[Full reference](REFERENCE.md) · [Orca setup](../extras/orca/README.md)

## Platforms and security boundaries

| Release platform | Shell isolation and limits |
| --- | --- |
| Linux · x86_64 / ARM64 | Landlock ABI ≥ 3, with Bubblewrap as a fallback. Restricted commands fail if isolation cannot start. Read-only files do not imply network isolation. |
| macOS · Intel / Apple Silicon | Seatbelt initialization failure blocks launch. Read-only mode alone does not block the network. |
| Windows · x86_64 / ARM64 | Job Objects manage process trees, not file access. An unsandboxed Shell can access files outside the workspace. Experimental `/permissions trial <command>` runs once in an AppContainer copy and discards changes. |

**Approval scope:** Option 6 lasts for the session. `/permissions global on` persists across projects and restarts. Inspect it with `/permissions global status` or disable it with `/permissions global off`. Explicit denials, mandatory prompts and plan mode still apply.

**Unsandboxed execution:** Only the interactive local host can select 5 or 6 for `shell` and `background_run`. Enter defaults to Deny. Option 6 appears only when the `workspace-write` backend is unavailable. In that case global auto-approval can also authorize unsandboxed execution, including `require_escalated`. With a working backend, escalation still requires one-time approval. Command `ask` rules and `/permissions once` force review. Subagents, peers, parked turns and detached runs cannot inherit the grant. Background processes retain their launch privileges for their lifetime.

**Networking:** `LYON_SHELL_NETWORK=deny` independently restricts shell processes and descendants, even with 5, 6 or filesystem isolation off. Unsupported platforms refuse to launch. This setting does not cover model, web or MCP connections.
