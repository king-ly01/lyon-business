# 在 Orca Chat 使用 Lyon

在运行工作区的机器上准备 Node.js 22+ 和已经配置好模型的 Lyon。Orca 的 Agent 列表是固定的。下列方法使用一个闲置的 Grok Chat 启动命令槽，界面仍显示原来的名称。先保存原命令以便恢复。选择 Settings → Agents 中该项的自定义启动命令，填入以下一行，替换为所在机器的绝对路径，然后新建该类型的 Chat。Orca 自己追加 `agent stdio`。SSH 工作区使用远端路径。

```text
/absolute/node /absolute/lyon-acp.mjs /absolute/lyon
/absolute/node /absolute/lyon-acp.mjs /absolute/lyon-business
"C:\Program Files\nodejs\node.exe" "C:\Apps\lyon-acp.mjs" "C:\Apps\lyon.exe"
```

新构建通过 `--prompt-stdin` 传入文本（UTF-8，最高 4 MiB）。已发布的 Rust 0.29.0、Go 0.14.0 等未提供此选项的版本需在命令末尾追加 `--legacy-argv`。旧版将消息放在子进程命令行中，限制 12000 字节，勿传秘密。Rust 如需允许读取工作区，可显式追加 `--allow-read`。Go 使用其已有的非交互读权限。适配器不把 Orca 的自动批准参数转换为 Shell 或写入授权。

TypeScript Lyon 2.3.2 自带 `acp`。选择一个空闲的 OpenCode 2.x 启动槽，只填 TypeScript 版 Lyon 可执行文件的绝对路径，让 Orca 追加 `acp`。注意不要误选同名的 Rust 二进制。

Rust 和 Go 桥接器只接受 `--allow-read` 和 `--legacy-argv` 作为前置配置。Orca 追加的 `agent --always-approve stdio` 可以启动桥接器，但不会授予额外权限。桥接器拒绝未知参数和绕过权限检查的选项。

首轮成功后可续接会话。`$XDG_STATE_HOME/lyon-orca`（默认 `~/.local/state/lyon-orca`）只保存工作区、可执行文件路径和会话 ID。换目录或换引擎时请新建会话。Unix 上，状态目录和文件必须属于当前用户，新建权限分别为 `0700` 和 `0600`。如果组或其他用户有任何权限，桥接器会拒绝使用该状态，不会自动修改权限。续接时也会拒绝符号链接和多重硬链接文件。

工具 ID 缺失或为 `null` 时，桥接器按同名工具的开始顺序配对。工具失败时，`_meta.status` 保留 CLI 的原始状态，`blocked` 表示权限拒绝，`unknown` 表示结果未知。错误文本会遮盖常见凭据，工具说明最多 512 字节。回合失败时可查看 CLI 错误消息和标准错误的前 4 KiB。标准输出单行超过 8 MiB 时，桥接器会中止该回合。

模型使用 CLI 默认配置。桥接器不支持外部 MCP 注入、附件、图形审批或历史回放。可在仓库根目录运行 `node --test extras/orca/lyon-acp.test.mjs`，通过本地模拟 CLI 验证桥接器。

在 Linux 上使用 Orca 7b2bcfed 的 `createAcpAgentConnection`、原生 `orca-provider-exec` 和本地模拟模型，验证了三个版本的多轮聊天、停止后继续和重启后续聊。Rust 和 Go 还验证了工具状态、拒绝越权调用和跨引擎会话隔离。取消时，桥接器在 Unix 上终止同一进程组，在 Windows 上调用 `taskkill /T /F`。Windows 进程树清理和桌面端完整点击流程尚未实测。
