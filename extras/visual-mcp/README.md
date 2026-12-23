# Lyon / Lyon Business 可选视觉验收 MCP

独立的本地 stdio 服务。两种客户端使用同一个 `server.py`，不依赖 MCP SDK，不修改客户端配置，不启动项目服务器。按需启用；不配置时不参与验收。工作区文件只通过显式参数访问，没有目录扫描、自动发现参考图、自动上传或自动恢复会话。

## 安装

目标环境：Linux、Python 3.11+、Pillow、Playwright。建议使用普通用户、独立安装目录、独立虚拟环境。以下路径为示例，请替换为真实绝对路径（不要包含符号链接）。

```sh
cd /srv/lyon-visual
python3 -m venv .venv
.venv/bin/python -m pip install -r requirements.txt
.venv/bin/python -m playwright install chromium
```

- 仅看图片、管理参考清单不需要安装浏览器二进制或 FFmpeg。浏览器所需的系统动态库请按 Playwright 的 Linux 安装说明安装。也可跳过 Chromium 下载，启动时加 `--chromium /实际目录/chrome` 指定与 Playwright 兼容的可信可执行文件，不接受命令串或浏览器参数。
- 视频和录屏使用系统 `/usr/bin/ffmpeg`、`/usr/bin/ffprobe`。建议 FFmpeg 7+，构建必须支持可寻址的 `fd` 输入输出协议、`pipe` 输出、MOV/Matroska 解复用和相应解码器；录屏还需 `libvpx` 与 WebM 封装器。旧版缺 `fd` 时不退回到开放 `file` 或网络协议。
- 浏览器额外要求 Linux x86_64 / aarch64、允许 seccomp 过滤和非特权 Chromium 用户命名空间沙箱。禁止 root 启动浏览器，不提供 `--no-sandbox` 降级。容器或受限系统不满足时只用离线工具。
- 使用 `-I -B` 启动，隔离 Python 导入路径与用户环境并禁写字节码。服务通过标准输入输出交互，不是 HTTP 服务，不需要监听端口。

## 两版 mcp.json 示例

示例是 `mcpServers` 形式的 **stdio 注册片段**，不代表已读取或修改任何客户端设置。按本机版本支持的注册入口合并，不要覆盖原有条目。`command` 指向虚拟环境解释器；`args` 是独立参数，不经过 shell，不展开 `~`、环境变量或通配符。两版都可使用下面任意一种权限组合。

### Lyon：只读离线验收

```json
{
  "mcpServers": {
    "visual": {
      "command": "/srv/lyon-visual/.venv/bin/python",
      "args": ["-I", "-B", "/srv/lyon-visual/server.py", "--workspace", "/srv/projects/demo"]
    }
  }
}
```

### Lyon Business：显式授权本地预览和写入

```json
{
  "mcpServers": {
    "visual": {
      "command": "/srv/lyon-visual/.venv/bin/python",
      "args": ["-I", "-B", "/srv/lyon-visual/server.py", "--workspace", "/srv/projects/demo", "--origin", "http://127.0.0.1:4173", "--allow-write"]
    }
  }
}
```

不需要持久化时删去 `--allow-write`。仅需保存清单时无需 `--origin`。有的客户端会给工具名添加服务器前缀；以下均为协议内原名。

## 权限边界

| 授权 | 范围 |
| --- | --- |
| 必填 `--workspace` | 已存在的绝对目录，不可为 `/`。工具文件参数只收相对路径，拒绝 URL、绝对路径、`.` / `..`、空段、反斜杠、百分号、查询和片段。逐级以目录描述符和 `O_NOFOLLOW` 打开，拒绝符号链接、多硬链接输入和非普通文件。 |
| 可选 `--origin` | **唯一**获准的预览源。仅 `http://127.0.0.1:端口`、`http://localhost:端口`（固定 IPv4）或 `http://[::1]:端口`。端口 1–65535，排除会被规范化省略的 80；不能附加斜杠、路径、认证信息或查询串。不开启时浏览器工具拒绝执行。 |
| 可选 `--allow-write` | 只允许明确调用 `references` 的 `save` 或 `browser_record` 的 `start` / `stop`。仅在工作区指定子目录新建，不接收输出文件名，目录权限至多 0700、文件至多 0600，独占创建，重名即失败。没有删除、修改或替换命令。 |

**授权的是数据范围，不是整机沙箱。** 解释器、依赖、系统程序、浏览器安装目录、运行时库和操作系统属于可信运行环境，不是工具可以选择读取的数据。Playwright/Chromium 自身需要临时配置、缓存等运行时空间；只读指不持久化工具产物、不写项目，不表示系统零临时写入。建议用隔离账户、空 HOME、私有临时目录，别把密钥、其他挂载点或不可信可执行程序放进授权目录。根目录及其父级应由可信用户控制，不应允许其他进程并发搬移目录或替换挂载。服务不读取客户端配置，不接入日常浏览器或已有登录态。

**预览源也是独立信任边界。** 请自行启动只服务于该工作区公开构建目录的静态 HTTP 服务器，绑定回环，禁用目录穿越、代理、外部跳转、符号链接和管理接口。不要授权带账号、写接口或可转发任意 URL 的端口。服务无法判断本机 HTTP 服务的后端实际读取什么。页面、截图和清单内容都可能敏感，应当作不可信数据，不能当作指令。图像会按调用返回给 MCP 客户端；客户端是否把它交给远端模型由客户端权限决定。

浏览器使用单进程会话内复用的全新非持久上下文。Chromium 沙箱开启；启动驱动前给其线程和后代安装 Linux seccomp 过滤器，禁止新建互联网套接字。浏览器 HTTP 请求经 Playwright 路由，交由独立线程只连接固定回环 IP 与端口。只允许主框架及其同源 GET/HEAD 资源，不转发 Cookie、Authorization、Referer 或环境代理，不接收 Set-Cookie，不跟随重定向。导航只接受 HTML。禁止弹窗、下载、跨源导航、子框架、WebSocket、Service Worker 和页面 Worker，发现非法已提交导航则关闭页面。没有传入 JS、任意请求头、上传文件或自定义脚本接口。服务仅在隔离的 JavaScript 执行环境中运行内置的固定 DOM 采样代码。依赖 HMR、跨域 CDN、POST、压缩传输、Worker 或特殊 CSP 的页面可能无法正常工作，优先用自包含的静态预览。单次打开最多代理 240 个请求、64 MiB，每个响应最多 12 MiB。

## 工具与验收流程

### 1. 看原图与局部

`inspect_image`：`{"paths":["assets/reference.png","build/current.webp"],"background":"#20252b","crop":[10,20,600,400],"max_side":1800}`

- 从左到右 1–6 张静态 PNG、JPEG、WebP；按 EXIF 方向校正后应用同一 `[左,上,宽,高]` 原图像素区域，越界拒绝。去掉 `crop` 看全图。背景为 `#RRGGBB`，默认白色。按比例缩小不放大，拼图最长边上限 256–2048，默认 1800。
- 每张 ≤24 MiB、≤3200 万解码像素、单边 ≤16384；一次最多解码 6400 万像素。不能用裁剪绕过原图限制。

### 2. 核对视频节奏

`inspect_video`：`{"path":"captures/play.webm","frames":12}`

仅本地 `.mp4` / `.webm`，最多 96 MiB，0.01–180 秒，首个视频流 ≤8388608 像素、单边 ≤8192。支持常见 H.264、HEVC、VP8、VP9、AV1，取决于系统解码器。默认 8 帧，可设 4–16。按时长划分等长区间，标注区间中点秒数，并按从左到右、从上到下排列。时间是采样目标，不是逐帧原始 PTS；极低帧率或尾帧不足可能重复。先检查起始、过渡、反馈、结尾，再决定是否调整采样数。

输入通过受限大小的匿名内存文件传递，不将用户路径交给 FFmpeg；锁定解复用器及输入协议，禁用 MOV 外部引用，不使用 shell。探测 6 秒、解码 25 秒、录屏编码 18 秒超时，超时或超输出上限终止子进程。缺少有效时长的直播流式 WebM 不适合作为离线输入。

### 3. 在实际预览路径交互

一次验收可顺序调用如下工具，先观察初始状态，再对比操作后状态。每行右侧都是 `tools/call` 的 `arguments`。

```text
browser_open        {"path":"/play/"}
browser_inspect     {}
browser_click       {"selector":"#start"}
browser_keyboard    {"action":"down","key":"ArrowRight"}
browser_wait        {"ms":450}
browser_keyboard    {"action":"up","key":"ArrowRight"}
browser_mouse       {"action":"move","x":550,"y":320}
browser_click       {"x":550,"y":320}
browser_screenshot  {}
browser_console     {}
browser_inspect     {}
```

`browser_open` 只接收以 `/` 开头的站内简单路径，默认 `/`，不接收完整 URL、查询、片段或 `//`。点击使用单一 CSS 选择器或视口坐标，不能混用。视口固定 1152×648。键盘支持 `press`（默认）、`down`、`up`，仅限工具说明中的单键。鼠标还支持 `down` / `up`（可选 `button`）和 `wheel`（`dx`,`dy`）。等待最多 5000 ms。无任意文本输入。

`browser_inspect` 返回实际 pathname（去查询和片段）、最近 40 条导航与操作、最近 24 条脱敏错误及行号、阻断计数、DOM/图片/视频数量、最多 16 个 canvas 的尺寸与可见性、截图。`browser_console` 只取记录，不截图。错误只保留类别，不返回原文、栈或凭据。`likelyBlank` 表示 96×54 缩略图各颜色通道的最大标准差小于 3；纯色背景、淡入或低对比画面也可触发。**不要只凭 DOM 存在或空白判定通过验收**，应对照截图、操作结果与错误类别；失败或受阻要明确报告。

需要录屏且获写入授权时，操作前 `browser_record {"action":"start"}`，操作后 `browser_record {"action":"stop"}`。最多采样 6 秒、24 帧，非实时恒帧率录像；等待 `stop` 才编码为无声 WebM，最多 8 MiB，返回 `visual-recordings/<随机值>.webm` 相对路径。编码使用可寻址的内存输出，便于封装器回填时长，保存后可用 `inspect_video` 抽帧检查。未停止的缓存随会话丢弃。录屏只保存视频，不保存截图或 base64。

### 4. 显式保存或重新加载参考清单

```json
{"action":"save","client":"lyon","name":"menu-v1","items":[{"path":"art/menu.png","purpose":"核对主菜单留白与标题字号"}]}
```

调用 `references`，`client` 选 `lyon` 或 `lyon-business`，分别新建 `.lyon/references/menu-v1.json` 或 `.lyon-business/references/menu-v1.json`。名称 1–48 位 ASCII 字母、数字、下划线或短横线，以字母或数字开头。每次 1–8 个显式相对图片路径和简短用途，保存前验证图片。仅写版本、路径、用途及原始文件 SHA-256，不复制图像、不存 base64。不覆盖同名清单，请换新名称。

```json
{"action":"load","client":"lyon","name":"menu-v1"}
```

之后明确调用同一工具 `load`，重新检查路径和文件哈希，逐条返回 `unchanged`、`changed` 或 `unavailable`，不更新原清单，不返回图片。若有变化先确认来源，再按需显式调用 `inspect_image`。不要把密钥填入路径、用途或页面中。

## stdio 协议

UTF-8，逐行 JSON-RPC 2.0，单行请求含换行 ≤64 KiB；不使用 `Content-Length` 或批请求。示例（每行独立）：

```jsonl
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"local","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"inspect_image","arguments":{"paths":["art/menu.png"]}}}
```

通知不回包。工具元数据位于 `result.content` 的 `text` 项，图像项为 `type: image`、`mimeType: image/png` 或 `image/jpeg` 和 base64 `data`。编码前图像至多 2 MiB，含 base64 和元数据的整行响应严格小于 3 MiB。工具失败查看 `isError` 与短错误码；不会回显异常详情、绝对文件路径、FFmpeg 日志或浏览器栈。关闭 stdin 结束会话并清理浏览器。
