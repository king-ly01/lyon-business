<h1 align="center">Lyon Business</h1>

<p align="center">
  <a href="https://github.com/king-ly01/lyon-business/stargazers"><img src="https://img.shields.io/github/stars/king-ly01/lyon-business?style=flat&amp;color=08C" alt="GitHub stars" /></a>
  <a href="https://github.com/king-ly01/lyon-business/releases/latest"><img src="https://img.shields.io/github/v/release/king-ly01/lyon-business?label=latest&amp;color=08C" alt="Latest release" /></a>
  <img src="https://img.shields.io/badge/license-unspecified-lightgrey" alt="License unspecified" />
  <img src="https://img.shields.io/badge/macOS%20%7C%20Windows%20%7C%20Linux-4493F8" alt="macOS | Windows | Linux" />
  <img src="https://img.shields.io/badge/Go-Native-292929?logo=go&amp;logoColor=white" alt="Go Native" />
</p>

<p align="center"><sub>中文 · <a href="docs/README.en.md">English</a> · <a href="docs/REFERENCE.md">技术参考（英文）</a></sub></p>

<h2 align="center">在终端里，从读懂代码到验证修改。</h2>

<p align="center">Lyon Business 是为日常终端工作打造的多模型 AI 编程 CLI，Go 原生程序启动轻快，无需额外语言运行时。<br />它采用 AGY / Codex 风格的「计划、执行、验证」循环，由本地权限规则决定哪些操作可以执行。</p>

## 一行安装

**Windows · PowerShell 5.1+ / pwsh**

```powershell
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; irm https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.ps1 | iex
```

**Linux · macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.sh | sh
```

安装器从 [GitHub Releases](https://github.com/king-ly01/lyon-business/releases) 下载并核对 `SHA256SUMS`。Windows 安装到 `%USERPROFILE%\.local\bin` 并更新用户 PATH；Linux 和 macOS 安装到 `~/.local/bin`，如有提示请将该目录加入 PATH。

**HarmonyOS PC · Linux musl（Alpine 等）**：`lyon-business-linux-amd64` / `lyon-business-linux-arm64` 以 `CGO_ENABLED=0` 纯静态构建，不依赖 glibc，可直接运行在 Alpine、Nix 与 HarmonyOS PC 上；安装器识别 `uname -s` 为 `HarmonyOS` / `OpenHarmony` / `OHOS` 并自动选择 Linux 包，无需额外参数。

<details>
<summary>镜像、代理、指定版本与源码构建</summary>

默认下载 `latest`。如需固定版本，请将示例中的标签换成已发布的版本。`LYON_BUSINESS_INSTALL_DIR` 可指定安装目录。

```sh
curl -fsSL https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.sh | LYON_BUSINESS_VERSION=v0.14.0 sh
```

```powershell
$env:LYON_BUSINESS_VERSION = 'v0.14.0'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; irm https://raw.githubusercontent.com/king-ly01/lyon-business/main/install.ps1 | iex
```

安装器直接下载 `lyon-business-系统-架构`（Windows 带 `.exe`），无需解压。`LYON_BUSINESS_RELEASE_BASE` 指向可信 HTTPS 仓库根地址，脚本会追加 `/releases/...`；它是安装器读取的唯一源变量，`LYON_BUSINESS_BASE_URL` 只指定 CLI 的模型端点，不参与下载。本地测试可用 `http://localhost` 或 `http://127.0.0.1`。校验表与程序来自同一来源，只能检查完整性。脚本本身仍从 GitHub 获取；代理在下载客户端中配置。

源码构建需要 Go 1.24+：

```sh
git clone https://github.com/king-ly01/lyon-business.git
cd lyon-business
go build -trimpath ./cmd/lyon-business
```

</details>

## 30 秒上手

1. 在项目目录运行 `lyon-business`。
2. 输入 `/connect`，选择供应商，确认地址、凭据和模型。
3. 输入 `/doctor`，检查当前工作区、权限和沙箱。然后试试：**“找出项目的测试入口，先告诉我你准备运行哪些命令。”**

## 核心功能

以下以当前源码为准。已发布版本可能有差异，可用 `lyon-business --help` 和 `/help` 核对。右栏为命令和流程示例。

<table>
<tr>
<td width="50%" valign="middle">

### 随时切换模型

用 `/connect` 接入云端或本地模型。任务运行中也能用 `/models` 切换：当前请求继续执行，下一次请求用新模型。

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

### 八种协议，一个客户端

OpenAI 兼容的 `chat` / `responses`，加上原生的 `anthropic`、`gemini`、`azure`、`azure-responses`、`ollama` 和 `bedrock`，用 `--api` 选择，或由端点自动识别。Bedrock 支持 AWS SigV4 签名与 Bearer API Key：区域优先取 `--aws-region`，其次配置文件，再次 `LYON_BUSINESS_AWS_REGION` / `AWS_REGION`，运行时根地址由区域推导；每次重试都重新签名，思考签名按凭据绑定原样回放。详见[技术参考](docs/REFERENCE.md#model-protocols-and-profiles)。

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

### 看得见的计划，能继续的任务

`update_tasks` 在终端底部显示进度，恢复会话时沿用最后一次成功更新的清单。模型读完代码就过早交还任务时，Lyon Business 会提醒它继续；重复失败时给出具体的重试线索。

</td>
<td width="50%" valign="middle">

```text
[x] 读取失败日志
[>] 修复解析器
[ ] 重跑测试
```

</td>
</tr>
<tr>
<td width="50%" valign="middle">

### 长日志，按需回读

大输出先显示首尾和关键错误。常见凭据脱敏后，副本存入私有目录（Unix 目录 `0700`、文件 `0600`），可用 `read_tool_output` 分页回读。`--compact-bytes` 可设置压缩阈值；回合内压缩失败时，本地摘要保留任务和错误线索。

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

### 分工、后台与独立运行

用 `delegate` 分派子任务，`background_run` 启动后台命令。`manage_task` 的 `verify` 操作通过结构化 `checks` 断言（如 `file_exists`、`json_field`、`regex`、`sha256`）验证已停止任务的结果。Linux 还可让单轮请求脱离终端运行。

</td>
<td width="50%" valign="middle">

```text
lyon-business --detach -p "解释递归"
lyon-business --list-runs
lyon-business --follow-run <ID>
lyon-business --cancel-run <ID>
```

</td>
</tr>
<tr>
<td width="50%" valign="middle">

### 决定哪些命令能运行

Linux 用 Landlock，macOS 用 Seatbelt。Windows 可通过 `/permissions trial` 在 AppContainer 副本中运行。普通 Shell 缺少隔离时，用 ↑↓ + Enter 选择授权范围。AGY 式 `/permissions global on` 跨项目生效，可能放行无沙箱命令。执行前审计写入失败则阻止启动。

</td>
<td width="50%" valign="middle">

```text
5. 无沙箱运行一次
6. 本会话无沙箱自动允许
3. 拒绝 (Esc)
/permissions global off
```

</td>
</tr>
<tr>
<td width="50%" valign="middle">

### 接入 Orca，诊断与更新

用 [ACP 桥接器](extras/orca/README.md) 在 Orca Chat 中调用 Lyon Business。`extras/orca/lyon-acp.mjs` 需要 Node.js 22+。`--doctor` 和 `/doctor` 共用诊断，`/update apply` 校验后更新，重启生效。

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

## 支持的模型供应商

<p><kbd>OpenAI</kbd> &nbsp; <kbd>DeepSeek</kbd> &nbsp; <kbd>OpenRouter</kbd> &nbsp; <kbd>Ollama</kbd> &nbsp; <kbd>任意 OpenAI 兼容 API</kbd></p>

## 从终端到自动化

先用 `lyon-business --plan` 阅读项目，再在交互会话中用 `/permissions check shell git status` 预览规则。`/permissions mode` 可查看会话策略。`permission-rules.json` 能为命令前缀和文件路径设置强制询问或拒绝。`/add-dir PATH @docs` 仅添加读取入口。子智能体可用只读探索或独立 Git 工作树；用 `/agents schedule auto` 调整并发。`delegate` 可设置权限上限、超时和 `verify` 断言，`max_verify_rounds` 限制修复轮数。

```sh
lyon-business --runtime-info --output-format json
lyon-business -p "运行现有测试并报告失败原因" --verify code --strict-verify --output-format stream-json
```

非交互任务要预先配置权限。从 `tasks_updated` 读取进度，按 `call_id` 配对工具事件，遇到 `unknown` 先检查副作用。严格验证要求 `PASS`；进程退出码为零本身不能证明产物符合预期。中断后用 `--resume ID` 继续，先查看工具日志和工作区改动。

## 常用斜杠命令

| 命令 | 用途 |
| --- | --- |
| `/connect` · `/models` | 添加连接、切换模型 |
| `/doctor` · `/status` | 检查环境、查看当前状态 |
| `/permissions` · `/permissions once` | 管理规则、要求下次可审批命令先询问 |
| `/resume` · `/diff` | 继续会话、检查工作区改动 |
| `/update` · `/update apply` | 检查版本、安装更新 |
| `/help` | 浏览命令与别名 |

[技术参考（英文）](docs/REFERENCE.md) · [Orca 接入](extras/orca/README.md)

## 平台与安全边界

| 发布平台 | Shell 隔离与限制 |
| --- | --- |
| Linux · x86_64 / ARM64 | Landlock ABI ≥ 3，不可用时尝试 Bubblewrap。无法建立受限环境则拒绝启动；文件只读不代表断网。 |
| macOS · Intel / Apple Silicon | Seatbelt 初始化失败则拒绝启动。文件只读不等于断网。 |
| Windows · x86_64 / ARM64 | Job Object 管理进程树，不隔离文件。普通 Shell 无沙箱授权可访问工作区外文件。实验性 `/permissions trial <command>` 在 AppContainer 副本中单次运行，丢弃改动。 |

**审批范围**：选项 6 仅限本会话。`/permissions global on` 会跨项目、跨重启生效；用 `/permissions global status` 查看，`/permissions global off` 关闭。显式拒绝、强制询问和计划模式仍有效。

**无沙箱执行**：仅本地主机交互回合能为 `shell` 和 `background_run` 选择 5 或 6。光标默认停在拒绝，直接回车即拒绝。仅在 `workspace-write` 后端不可用时才有 6，此时全局自动批准也可能允许无沙箱执行，包括 `require_escalated`。后端正常时，提权请求仍需单次批准。命令规则 `ask` 与 `/permissions once` 强制询问。子智能体、远端终端、挂起和脱离终端的回合不能继承此授权。后台进程在其整个生命周期内保留启动权限。

**网络**：`LYON_SHELL_NETWORK=deny` 单独限制 Shell 及其子进程，即使选择 5、6 或关闭文件沙箱也生效。不支持该限制的平台会拒绝启动。模型请求、Web 和 MCP 连接不在此范围内。

### Copy-friendly terminal output

Interactive replies use terminal soft wrap by default. `/copy-mode off` restores classic frames for future replies; `/copy-mode status` reports the current layout. Use `/copy last` for the exact Markdown, `/copy code` for the last fenced block, `/copy thinking` for visible thinking, or `/copy all` for the assistant's full turn. Rendering alone never writes to the clipboard.

`LYON_CLIPBOARD=auto` tries the local desktop clipboard, then OSC 52. Over SSH it uses only the terminal. Set `native`, `osc52`, or `off` to override. A terminal can ignore OSC 52; “Sent to terminal” is not a clipboard acknowledgment. Page Up/Down reviews history, End returns to live output, and `LYON_MOUSE=1` opts into mouse reporting instead of the default native drag selection.
