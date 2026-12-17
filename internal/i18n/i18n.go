package i18n

import (
	"fmt"
	"strings"
)

const DefaultLang = "zh-CN"

type Language struct {
	Code       string
	Name       string
	NativeName string
	PromptHint string
}

var languages = []Language{
	{Code: "zh-CN", Name: "Chinese (Simplified)", NativeName: "简体中文", PromptHint: "请使用简体中文回复用户。"},
	{Code: "zh-TW", Name: "Chinese (Traditional)", NativeName: "繁體中文", PromptHint: "請使用繁體中文回覆使用者。"},
	{Code: "en", Name: "English", NativeName: "English", PromptHint: "Respond to the user in English."},
	{Code: "ja", Name: "Japanese", NativeName: "日本語", PromptHint: "日本語でユーザーに回答してください。"},
	{Code: "ko", Name: "Korean", NativeName: "한국어", PromptHint: "한국어로 사용자에게 답변해 주세요."},
	{Code: "es", Name: "Spanish", NativeName: "Español", PromptHint: "Responde al usuario en español."},
	{Code: "fr", Name: "French", NativeName: "Français", PromptHint: "Réponds à l'utilisateur en français."},
	{Code: "de", Name: "German", NativeName: "Deutsch", PromptHint: "Antworte dem Benutzer auf Deutsch."},
	{Code: "pt", Name: "Portuguese", NativeName: "Português", PromptHint: "Responda ao usuário em português."},
	{Code: "ru", Name: "Russian", NativeName: "Русский", PromptHint: "Отвечайте пользователю на русском языке."},
	{Code: "ar", Name: "Arabic", NativeName: "العربية", PromptHint: "أجب على المستخدم باللغة العربية."},
	{Code: "hi", Name: "Hindi", NativeName: "हिन्दी", PromptHint: "उपयोगकर्ता को हिन्दी में उत्तर दें।"},
}

var langByCode = func() map[string]Language {
	m := make(map[string]Language, len(languages))
	for _, l := range languages {
		m[l.Code] = l
	}
	return m
}()

// AllLanguages returns all 12 supported languages in display order.
func AllLanguages() []Language {
	out := make([]Language, len(languages))
	copy(out, languages)
	return out
}

// NormalizeLang normalizes a language tag to one of the 12 supported codes, falling back to DefaultLang.
func NormalizeLang(code string) string {
	c := strings.TrimSpace(code)
	if c == "" {
		return DefaultLang
	}
	lower := strings.ToLower(strings.ReplaceAll(c, "_", "-"))
	switch lower {
	case "zh", "zh-cn", "zh-hans", "zh-sg":
		return "zh-CN"
	case "zh-tw", "zh-hant", "zh-hk", "zh-mo":
		return "zh-TW"
	case "en", "en-us", "en-gb":
		return "en"
	case "ja", "ja-jp":
		return "ja"
	case "ko", "ko-kr":
		return "ko"
	case "es", "es-es", "es-mx":
		return "es"
	case "fr", "fr-fr":
		return "fr"
	case "de", "de-de":
		return "de"
	case "pt", "pt-br", "pt-pt":
		return "pt"
	case "ru", "ru-ru":
		return "ru"
	case "ar", "ar-sa":
		return "ar"
	case "hi", "hi-in":
		return "hi"
	}
	for _, l := range languages {
		if strings.EqualFold(l.Code, c) {
			return l.Code
		}
	}
	return DefaultLang
}

// Lookup returns the Language metadata for the given code.
func Lookup(code string) Language {
	norm := NormalizeLang(code)
	return langByCode[norm]
}

// SystemPromptHint returns a language instruction for the model when non-default language is active,
// or empty string when using DefaultLang (zh-CN) unless explicitly requested.
func SystemPromptHint(lang string) string {
	norm := NormalizeLang(lang)
	if norm == DefaultLang {
		return ""
	}
	return langByCode[norm].PromptHint
}

var catalog = map[string]map[string]string{
	"zh-CN": {
		"welcome_hint":           "输入消息开始对话，输入 / 打开命令菜单，Ctrl+C 中断当前任务。",
		"no_model_hint":          "尚未配置模型连接，请先运行 /connect 配置提供商或设置环境变量。",
		"prompt_placeholder":     "输入消息或 /命令...",
		"thinking":               "思考中...",
		"thought_done":           "思考完成",
		"tool_running":           "执行工具: %s",
		"tool_done":              "工具完成: %s",
		"approval_title":         "工具权限确认: %s",
		"approval_once":          "允许本次执行 (y / 1)",
		"approval_session":       "本会话始终允许此类操作 (a / 2)",
		"approval_deny":          "拒绝执行 (n / 3)",
		"approval_denied_msg":    "用户拒绝了工具 %s 的执行。",
		"plan_mode_blocked":      "当前处于 Plan 只读模式，已阻止写入/执行类工具 %s。使用 /mode 切换到 auto 模式。",
		"quota_error_advice":     "当前模型配额已耗尽或上游账号受限 (%s)。请使用 /models 切换到其他可用模型，或使用 /connect 更换提供商。",
		"lang_switched":          "界面语言已切换为: %s (%s)",
		"mode_switched":          "执行模式已切换为: %s",
		"session_created":        "已创建新会话: %s",
		"session_resumed":        "已恢复会话: %s (%d 条消息)",
		"session_compacted":      "已压缩会话上下文（%d -> %d 条消息）。",
		"no_sessions":            "当前目录暂无会话。",
		"no_tasks":               "当前没有后台任务。",
		"cancelled":              "已取消当前操作。",
		"goodbye":                "再见！",
		"help_title":             "Lyonex 可用命令",
		"connect_title":          "选择模型提供商",
		"models_title":           "选择模型",
		"models_fetching":        "正在获取可用模型列表...",
		"models_switched":        "已切换模型为: %s",
		"perm_scope_title":       "选择要编辑的权限作用域",
		"perm_cap_title":         "编辑权限 (%s) — 选择能力项",
		"perm_saved":             "权限已保存 (%s): %s = %s",
		"question_custom":        "自定义输入...",
		"question_submit":        "提交选择",
		"custom_input_prompt":    "请输入自定义内容: ",
		"status_title":           "Lyonex 状态",
		"skills_title":           "已加载 Skills",
		"no_skills":              "未发现可用 Skill。",
		"mcp_title":              "MCP 服务器",
		"no_mcp":                 "未配置 MCP 服务器。",
		"mode_title":             "选择执行模式",
		"mode_auto_desc":         "自动执行（按权限规则审批写/命令/网络操作）",
		"mode_plan_desc":         "只读规划模式（阻止写文件与执行命令）",
		"sessions_title":         "历史会话",
		"resume_title":           "选择要恢复的会话",
		"tasks_title":            "后台任务",
		"diff_title":             "工作区 Git 变更摘要",
		"diff_empty":             "工作区干净，暂无未提交变更。",
		"diff_no_git":            "当前目录不是 Git 仓库。",
		"connect_provider":       "选择模型提供商",
		"connect_profile_name":   "配置名称",
		"connect_base_url":       "Base URL",
		"connect_api_type":       "接口类型 (chat / responses)",
		"connect_model":          "模型 ID",
		"connect_api_key":        "API Key（留空则读取环境变量或保持不变）",
		"connect_saved":          "已保存配置 %q (%s / %s)",
		"models_fallback":        "模型发现接口不可用 (%s)，回退到预设/手动选择。",
		"models_manual_prompt":   "输入自定义模型 ID",
		"perm_decision_title":    "设置 %s (%s) 的权限策略",
		"perm_allow":             "allow — 自动允许",
		"perm_ask":               "ask — 每次询问",
		"perm_deny":              "deny — 始终拒绝",
		"thought_summary":        "思考完成 (%d 字符, %.1fs)",
		"max_steps_reached":      "已达到最大推理步数限制 (%d 步)。",
		"compact_nothing":        "当前会话消息较少，无需压缩。",
		"cmd_help":               "显示帮助与命令列表",
		"cmd_connect":            "配置或切换模型提供商连接",
		"cmd_models":             "发现并切换当前模型",
		"cmd_permissions":        "管理项目/全局/会话工具权限",
		"cmd_trust":              "信任或撤销信任当前工作区的项目配置",
		"trust_status_trusted":   "工作区 %s 已受信任：项目配置可放宽或收紧权限。",
		"trust_status_untrusted": "工作区 %s 未受信任：项目配置只能收紧权限，不能放宽。使用 /trust 信任后才完整生效。",
		"trust_allowed":          "已信任工作区 %s：项目配置现已完整生效。",
		"trust_revoked":          "已撤销对 %s 的信任：项目配置只能收紧权限。",
		"trust_action_allow":     "信任 — 允许项目配置放宽权限",
		"trust_action_revoke":    "撤销信任 — 项目配置只能收紧权限",
		"cmd_language":           "切换界面语言 (12 种语言)",
		"cmd_mode":               "切换 auto / plan 模式",
		"cmd_new":                "新建空白会话",
		"cmd_resume":             "恢复历史会话",
		"cmd_sessions":           "列出历史会话",
		"cmd_compact":            "压缩当前会话上下文",
		"cmd_diff":               "查看工作区 git diff 摘要",
		"cmd_cd":                 "切换当前工作目录并重载项目权限",
		"cd_switched":            "工作目录已切换至: %s",
		"cmd_tasks":              "查看或管理后台运行任务",
		"cmd_mcps":               "查看 MCP 服务器与工具状态",
		"cmd_hooks":              "查看或重载 pre_tool/post_tool 钩子",
		"cmd_agents":             "查看或使用自定义 Agent",
		"cmd_swarm":              "启动多 Agent 协同任务",
		"cmd_plugins":            "查看并重载 Lyonex 原生扩展",
		"cmd_memory":             "查看或检索项目持久记忆",
		"cmd_remember":           "写入项目持久记忆",
		"cmd_forget":             "删除项目持久记忆",
		"cmd_undo":               "撤销上一轮对话与文件修改",
		"cmd_redo":               "重做已撤销的对话与文件修改",
		"cmd_fork":               "分叉当前会话为新会话",
		"cmd_pin":                "固定当前模型或指定条目",
		"cmd_unpin":              "取消固定条目",
		"cmd_export":             "导出当前会话为 Markdown",
		"cmd_worktrees":          "查看或清理 git worktree",
		"cmd_update":             "检查并更新 Lyonex 发行版本",
		"cmd_clear":              "清屏",
		"cmd_status":             "查看当前配置与会话状态",
		"cmd_exit":               "退出 Lyonex",

		"max_tool_calls_reached":     "已达到本轮最大工具调用次数限制 (%d 次)。",
		"models_cache_refreshed":     "已刷新模型缓存：%d 个提供商，%d 个模型",
		"models_cache_refresh_label": "刷新模型缓存",
		"circuit_breaker_abort":      "连续或重复工具调用失败已触发熔断 (%s)，已中止当前轮次以防止死循环空转。",
		"session_sharing_host":       "已开启会话实时共享：%s（PID %d）。",
		"session_sharing_attached":   "已实时接入共享会话 %s（宿主 PID %d，%s）。",
		"session_sharing_takeover":   "原宿主已退出，已自动接管会话（%s）。",
		"session_replay_header":      "--- 会话历史回放 (%d 条消息) ---",
		"session_replay_end":         "--- 回放结束 ---",
		"cmd_effort":                 "设置推理强度",
		"cmd_thinking":               "切换思考显示",
		"effort_title":               "选择推理强度",
		"effort_switched":            "推理强度已切换为: %s",
		"thinking_title":             "思考显示",
		"thinking_switched_on":       "已开启思考显示。",
		"thinking_switched_off":      "已关闭思考显示。",
		"models_saved_default":       "已保存默认模型: %s",
		"cmd_btw":                    "提出临时旁路问题（不写入当前会话历史）",
		"cmd_rename":                 "重命名当前会话",
		"cmd_handoff":                "总结当前会话并移交到新会话",
		"cmd_timeline":               "查看对话轮次与工具执行时间线",
		"cmd_context":                "查看当前上下文窗口占用详情",
		"cmd_usage":                  "查看当前会话 Token 用量统计",
		"cmd_add_dir":                "添加额外可读取的工作区目录",
		"cmd_boost":                  "切换深度推理 Boost 模式",
		"cmd_review":                 "对工作区变更执行自动代码审查",
		"usage_title":                "会话 Token 用量",
		"context_title":              "上下文窗口明细",
		"timeline_title":             "会话时间线",
		"handoff_title":              "会话交接",
		"rename_saved":               "已重命名会话为: %s",
		"agent_switched":             "当前 Agent 已切换为: %s",
		"agent_reset":                "已重置为默认主 Agent。",
		"boost_enabled":              "已开启 Boost 模式（高推理强度与更高步数预算）。",
		"boost_disabled":             "已关闭 Boost 模式（已恢复先前配置）。",
		"add_dir_added":              "已添加额外目录: %s",
	},
	"zh-TW": {
		"welcome_hint":           "輸入訊息開始對話，輸入 / 開啟命令選單，Ctrl+C 中斷目前任務。",
		"no_model_hint":          "尚未設定模型連線，請先執行 /connect 設定供應商。",
		"thinking":               "思考中...",
		"thought_done":           "思考完成",
		"approval_title":         "工具權限確認: %s",
		"approval_once":          "允許本次執行 (y / 1)",
		"approval_session":       "本工作階段始終允許 (a / 2)",
		"approval_deny":          "拒絕執行 (n / 3)",
		"approval_denied_msg":    "使用者拒絕了工具 %s 的執行。",
		"plan_mode_blocked":      "目前處於 Plan 唯讀模式，已阻止工具 %s。請使用 /mode 切換至 auto 模式。",
		"quota_error_advice":     "目前模型配額已用盡或上游帳號受限 (%s)。請使用 /models 切換至其他模型。",
		"lang_switched":          "介面語言已切換為: %s (%s)",
		"mode_switched":          "執行模式已切換為: %s",
		"session_created":        "已建立新工作階段: %s",
		"session_resumed":        "已恢復工作階段: %s (%d 則訊息)",
		"session_compacted":      "已壓縮上下文（%d -> %d 則訊息）。",
		"cancelled":              "已取消目前操作。",
		"goodbye":                "再見！",
		"question_custom":        "自訂輸入...",
		"question_submit":        "提交選擇",
		"cmd_trust":              "信任或撤銷信任目前工作區的專案設定",
		"trust_status_trusted":   "工作區 %s 已受信任：專案設定可放寬或收緊權限。",
		"trust_status_untrusted": "工作區 %s 未受信任：專案設定只能收緊權限，不能放寬。使用 /trust 信任後才完整生效。",
		"trust_allowed":          "已信任工作區 %s：專案設定現已完整生效。",
		"trust_revoked":          "已撤銷對 %s 的信任：專案設定只能收緊權限。",
		"trust_action_allow":     "信任 — 允許專案設定放寬權限",
		"trust_action_revoke":    "撤銷信任 — 專案設定只能收緊權限",

		"max_tool_calls_reached":     "已達到本輪最大工具呼叫次數限制 (%d 次)。",
		"models_cache_refreshed":     "已重新整理模型快取：%d 個供應商，%d 個模型",
		"models_cache_refresh_label": "重新整理模型快取",
		"circuit_breaker_abort":      "連續或重複工具呼叫失敗已觸發熔斷 (%s)，已中止目前輪次以防止死循環空轉。",
		"session_sharing_host":       "已開啟工作階段即時共享：%s（PID %d）。",
		"session_sharing_attached":   "已即時接入共享工作階段 %s（宿主 PID %d，%s）。",
		"session_sharing_takeover":   "原宿主已退出，已自動接管工作階段（%s）。",
		"session_replay_header":      "--- 工作階段歷史回放 (%d 則訊息) ---",
		"session_replay_end":         "--- 回放結束 ---",
		"no_sessions":                "目前目錄暫無工作階段。",
		"cmd_effort":                 "設定推理強度",
		"cmd_thinking":               "切換思考顯示",
		"effort_title":               "選擇推理強度",
		"effort_switched":            "推理強度已切換為: %s",
		"thinking_title":             "思考顯示",
		"thinking_switched_on":       "已開啟思考顯示。",
		"thinking_switched_off":      "已關閉思考顯示。",
		"models_saved_default":       "已儲存預設模型: %s",
		"mode_auto_desc":             "自動執行（依權限規則審批寫入/命令/網路操作）",
		"mode_plan_desc":             "唯讀規劃模式（阻止寫入檔案與執行命令）",
		"cmd_btw":                    "提出臨時旁路問題（不寫入目前工作階段歷史）",
		"cmd_rename":                 "重新命名目前工作階段",
		"cmd_handoff":                "總結目前工作階段並移交至新工作階段",
		"cmd_timeline":               "檢視對話輪次與工具執行時間軸",
		"cmd_context":                "檢視目前上下文視窗佔用詳情",
		"cmd_usage":                  "檢視目前工作階段 Token 用量統計",
		"cmd_add_dir":                "新增額外可讀取的工作區目錄",
		"cmd_boost":                  "切換深度推理 Boost 模式",
		"cmd_review":                 "對工作區變更執行自動程式碼審查",
		"usage_title":                "工作階段 Token 用量",
		"context_title":              "上下文視窗明細",
		"timeline_title":             "工作階段時間軸",
		"handoff_title":              "工作階段交接",
		"rename_saved":               "已將工作階段重新命名為: %s",
		"agent_switched":             "目前 Agent 已切換為: %s",
		"agent_reset":                "已重設為預設主 Agent。",
		"boost_enabled":              "已開啟 Boost 模式（高推理強度與更高步數預算）。",
		"boost_disabled":             "已關閉 Boost 模式（已恢復先前設定）。",
		"add_dir_added":              "已新增額外目錄: %s",
	},
	"en": {
		"welcome_hint":           "Type a message to start, / for commands, Ctrl+C to cancel.",
		"no_model_hint":          "No model configured yet. Run /connect to set up a provider.",
		"prompt_placeholder":     "Message or /command...",
		"thinking":               "Thinking...",
		"thought_done":           "Thought complete",
		"tool_running":           "Running tool: %s",
		"tool_done":              "Tool done: %s",
		"approval_title":         "Tool approval required: %s",
		"approval_once":          "Allow once (y / 1)",
		"approval_session":       "Allow for this session (a / 2)",
		"approval_deny":          "Deny (n / 3)",
		"approval_denied_msg":    "User denied execution of tool %s.",
		"plan_mode_blocked":      "Blocked tool %s in plan (read-only) mode. Use /mode to switch to auto.",
		"quota_error_advice":     "Model quota exhausted or upstream account restricted (%s). Switch to another model with /models or change provider with /connect.",
		"lang_switched":          "Language switched to: %s (%s)",
		"mode_switched":          "Mode switched to: %s",
		"session_created":        "Started new session: %s",
		"session_resumed":        "Resumed session: %s (%d messages)",
		"session_compacted":      "Compacted session context (%d -> %d messages).",
		"no_sessions":            "No saved sessions in current directory.",
		"no_tasks":               "No background tasks.",
		"cancelled":              "Operation cancelled.",
		"goodbye":                "Goodbye!",
		"help_title":             "Lyonex Commands",
		"connect_title":          "Select Model Provider",
		"models_title":           "Select Model",
		"models_fetching":        "Fetching available models...",
		"models_switched":        "Switched model to: %s",
		"perm_scope_title":       "Select permission scope to edit",
		"perm_cap_title":         "Edit permissions (%s) — select capability",
		"perm_saved":             "Saved permission (%s): %s = %s",
		"question_custom":        "Custom input...",
		"question_submit":        "Submit selection",
		"custom_input_prompt":    "Enter custom response: ",
		"status_title":           "Lyonex Status",
		"skills_title":           "Loaded Skills",
		"no_skills":              "No skills discovered.",
		"mcp_title":              "MCP Servers",
		"no_mcp":                 "No MCP servers configured.",
		"mode_title":             "Select execution mode",
		"mode_auto_desc":         "normal execution (permissions apply)",
		"mode_plan_desc":         "read-only planning (blocks write & shell)",
		"sessions_title":         "Saved Sessions",
		"resume_title":           "Select session to resume",
		"tasks_title":            "Background Tasks",
		"diff_title":             "Workspace Git Diff Summary",
		"diff_empty":             "Working tree is clean.",
		"diff_no_git":            "Current workspace is not a git repository.",
		"connect_provider":       "Select Model Provider",
		"connect_profile_name":   "Profile name",
		"connect_base_url":       "Base URL",
		"connect_api_type":       "API mode (chat / responses)",
		"connect_model":          "Model ID",
		"connect_api_key":        "API Key (leave blank to use env var or keep existing)",
		"connect_saved":          "Saved profile %q (%s / %s)",
		"models_fallback":        "Model discovery unavailable (%s); falling back to preset/manual entry.",
		"models_manual_prompt":   "Enter custom model ID",
		"perm_decision_title":    "Set decision for %s (%s)",
		"perm_allow":             "allow — allow automatically",
		"perm_ask":               "ask — ask before running",
		"perm_deny":              "deny — always deny",
		"thought_summary":        "Thought (%d chars, %.1fs)",
		"max_steps_reached":      "Reached maximum reasoning steps (%d).",
		"compact_nothing":        "Session is already compact.",
		"cmd_help":               "Show help and commands",
		"cmd_connect":            "Configure or switch model provider",
		"cmd_models":             "Discover and switch active model",
		"cmd_permissions":        "Manage project/global/session permissions",
		"cmd_trust":              "Trust or revoke the current workspace's project settings",
		"trust_status_trusted":   "Workspace %s is trusted: its project settings may relax or tighten permissions.",
		"trust_status_untrusted": "Workspace %s is not trusted: its project settings can only tighten permissions, never relax them, until you trust it with /trust.",
		"trust_allowed":          "Trusted workspace %s: its project settings now apply in full.",
		"trust_revoked":          "Revoked trust for %s: its project settings can only tighten permissions.",
		"trust_action_allow":     "allow — trust this workspace so project settings may relax permissions",
		"trust_action_revoke":    "revoke — project settings may only tighten permissions",
		"cmd_language":           "Switch UI language (12 languages)",
		"cmd_mode":               "Toggle auto / plan mode",
		"cmd_new":                "Start a new session",
		"cmd_resume":             "Resume a previous session",
		"cmd_sessions":           "List saved sessions",
		"cmd_compact":            "Compact current session context",
		"cmd_diff":               "Show workspace git diff summary",
		"cmd_cd":                 "Change workspace directory and reload project permissions",
		"cd_switched":            "Workspace switched to: %s",
		"cmd_tasks":              "List or manage background tasks",
		"cmd_mcps":               "Inspect MCP servers and tools",
		"cmd_hooks":              "Inspect or reload pre_tool/post_tool hooks",
		"cmd_agents":             "List or inspect custom agents",
		"cmd_swarm":              "Run structured multi-agent swarm task",
		"cmd_plugins":            "Overview and reload Lyonex native extensions",
		"cmd_memory":             "List or search persistent project memories",
		"cmd_remember":           "Save persistent project memory",
		"cmd_forget":             "Delete persistent project memory",
		"cmd_undo":               "Undo last conversation turn and file edits",
		"cmd_redo":               "Redo last undone turn and file edits",
		"cmd_fork":               "Fork current session into a new session",
		"cmd_pin":                "Pin active model or item",
		"cmd_unpin":              "Unpin an item",
		"cmd_export":             "Export current session to Markdown",
		"cmd_worktrees":          "List or prune git worktrees",
		"cmd_update":             "Check or apply Lyonex release updates",
		"cmd_clear":              "Clear terminal screen",
		"cmd_status":             "Show current config and session status",
		"cmd_exit":               "Exit Lyonex",

		"max_tool_calls_reached":     "Reached maximum tool call limit (%d) for this turn.",
		"models_cache_refreshed":     "Refreshed model cache: %d provider(s), %d models",
		"models_cache_refresh_label": "Refresh model cache",
		"circuit_breaker_abort":      "Repeated tool failure circuit breaker tripped (%s); stopping turn to avoid an infinite loop.",
		"session_sharing_host":       "Live session sharing active on %s (PID %d).",
		"session_sharing_attached":   "Attached to live session %s (host PID %d at %s).",
		"session_sharing_takeover":   "Session host exited; took over as host on %s.",
		"session_replay_header":      "--- Session replay (%d messages) ---",
		"session_replay_end":         "--- End of session replay ---",
		"cmd_effort":                 "Set reasoning effort for the active model",
		"cmd_thinking":               "Toggle thinking display",
		"effort_title":               "Select Reasoning Effort",
		"effort_switched":            "Reasoning effort switched to: %s",
		"thinking_title":             "Show Thinking",
		"thinking_switched_on":       "Show Thinking is now on.",
		"thinking_switched_off":      "Show Thinking is now off.",
		"models_saved_default":       "Saved default model: %s",
		"cmd_btw":                    "Ask a quick side question without altering session history",
		"cmd_rename":                 "Rename the current session",
		"cmd_handoff":                "Summarize current session into a fresh handoff session",
		"cmd_timeline":               "Inspect conversation turns and tool timeline",
		"cmd_context":                "Inspect active context window breakdown",
		"cmd_usage":                  "Show session token usage summary",
		"cmd_add_dir":                "Add an extra readable directory to workspace scope",
		"cmd_boost":                  "Toggle deep-thinking boost mode",
		"cmd_review":                 "Run an automated code review on workspace changes",
		"usage_title":                "Session Token Usage",
		"context_title":              "Context Window Breakdown",
		"timeline_title":             "Session Timeline",
		"handoff_title":              "Session Handoff",
		"rename_saved":               "Renamed session to: %s",
		"agent_switched":             "Active agent switched to: %s",
		"agent_reset":                "Reset to default main agent.",
		"boost_enabled":              "Boost mode enabled (high reasoning effort + deeper step budget).",
		"boost_disabled":             "Boost mode disabled (restored previous settings).",
		"add_dir_added":              "Added extra directory: %s",
	},
	"ja": {
		"welcome_hint":           "メッセージを入力して開始。/ でコマンド、Ctrl+C で中断。",
		"thinking":               "思考中...",
		"approval_title":         "ツール実行の承認: %s",
		"approval_once":          "今回のみ許可 (y / 1)",
		"approval_session":       "このセッションで常に許可 (a / 2)",
		"approval_deny":          "拒否 (n / 3)",
		"quota_error_advice":     "モデルのクォータが枯渇したか制限されています (%s)。/models で別のモデルに切り替えてください。",
		"lang_switched":          "言語を切り替えました: %s (%s)",
		"goodbye":                "さようなら！",
		"cmd_trust":              "現在のワークスペースのプロジェクト設定を信頼または取り消し",
		"trust_status_trusted":   "ワークスペース %s は信頼されています。プロジェクト設定は権限を緩和・強化できます。",
		"trust_status_untrusted": "ワークスペース %s は信頼されていません。プロジェクト設定は権限を強化のみ可能で、緩和はできません。/trust で信頼すると完全に適用されます。",
		"trust_allowed":          "ワークスペース %s を信頼しました。プロジェクト設定が完全に適用されます。",
		"trust_revoked":          "%s の信頼を取り消しました。プロジェクト設定は権限を強化のみ可能です。",
		"trust_action_allow":     "許可 — このワークスペースを信頼し、プロジェクト設定による権限の緩和を許可",
		"trust_action_revoke":    "取り消し — プロジェクト設定は権限を強化のみ可能",

		"max_tool_calls_reached":     "このターンのツール呼び出し上限 (%d 回) に達しました。",
		"models_cache_refreshed":     "モデルキャッシュを更新しました: プロバイダー %d 件、モデル %d 件",
		"models_cache_refresh_label": "モデルキャッシュを更新",
	},
	"ko": {
		"welcome_hint":           "메시지를 입력해 시작하세요. / 명령어 메뉴, Ctrl+C 중단.",
		"thinking":               "생각 중...",
		"approval_title":         "도구 실행 승인: %s",
		"approval_once":          "이번만 허용 (y / 1)",
		"approval_session":       "이 세션에서 항상 허용 (a / 2)",
		"approval_deny":          "거부 (n / 3)",
		"quota_error_advice":     "모델 할당량이 소진되었거나 제한되었습니다 (%s). /models 명령으로 다른 모델로 전환하세요.",
		"lang_switched":          "언어가 변경되었습니다: %s (%s)",
		"goodbye":                "안녕히 가세요!",
		"cmd_trust":              "현재 워크스페이스의 프로젝트 설정을 신뢰하거나 취소",
		"trust_status_trusted":   "워크스페이스 %s은(는) 신뢰됩니다. 프로젝트 설정은 권한을 완화하거나 강화할 수 있습니다.",
		"trust_status_untrusted": "워크스페이스 %s은(는) 신뢰되지 않습니다. 프로젝트 설정은 권한을 강화하기만 하며 완화할 수 없습니다. /trust로 신뢰해야 완전히 적용됩니다.",
		"trust_allowed":          "워크스페이스 %s을(를) 신뢰합니다. 프로젝트 설정이 완전히 적용됩니다.",
		"trust_revoked":          "%s의 신뢰를 취소했습니다. 프로젝트 설정은 권한을 강화하기만 합니다.",
		"trust_action_allow":     "허용 — 이 워크스페이스를 신뢰하여 프로젝트 설정이 권한을 완화할 수 있게 함",
		"trust_action_revoke":    "취소 — 프로젝트 설정은 권한을 강화만 가능",

		"max_tool_calls_reached":     "이 턴의 도구 호출 한도 (%d회)에 도달했습니다.",
		"models_cache_refreshed":     "모델 캐시를 새로 고쳤습니다: 제공자 %d개, 모델 %d개",
		"models_cache_refresh_label": "모델 캐시 새로 고침",
	},
	"es": {
		"welcome_hint":           "Escribe un mensaje para comenzar, / para comandos, Ctrl+C para cancelar.",
		"thinking":               "Pensando...",
		"approval_title":         "Aprobación de herramienta: %s",
		"approval_once":          "Permitir una vez (y / 1)",
		"approval_session":       "Permitir en esta sesión (a / 2)",
		"approval_deny":          "Denegar (n / 3)",
		"quota_error_advice":     "Cuota del modelo agotada o cuenta restringida (%s). Cambia de modelo con /models.",
		"lang_switched":          "Idioma cambiado a: %s (%s)",
		"goodbye":                "¡Adiós!",
		"cmd_trust":              "Confiar en la configuración del proyecto del espacio de trabajo actual o revocar la confianza",
		"trust_status_trusted":   "El espacio de trabajo %s es de confianza: su configuración del proyecto puede relajar o restringir permisos.",
		"trust_status_untrusted": "El espacio de trabajo %s no es de confianza: su configuración del proyecto solo puede restringir permisos, nunca relajarlos, hasta que confíes en él con /trust.",
		"trust_allowed":          "Espacio de trabajo %s confiable: su configuración del proyecto ya se aplica por completo.",
		"trust_revoked":          "Confianza revocada para %s: su configuración del proyecto solo puede restringir permisos.",
		"trust_action_allow":     "permitir — confiar en este espacio de trabajo para que su configuración relaje permisos",
		"trust_action_revoke":    "revocar — la configuración del proyecto solo puede restringir permisos",

		"max_tool_calls_reached":     "Se alcanzó el límite de llamadas a herramientas (%d) para este turno.",
		"models_cache_refreshed":     "Caché de modelos actualizada: %d proveedor(es), %d modelos",
		"models_cache_refresh_label": "Actualizar caché de modelos",
	},
	"fr": {
		"welcome_hint":           "Tapez un message pour commencer, / pour les commandes, Ctrl+C pour annuler.",
		"thinking":               "Réflexion...",
		"approval_title":         "Approbation d'outil : %s",
		"approval_once":          "Autoriser une fois (y / 1)",
		"approval_session":       "Autoriser pour cette session (a / 2)",
		"approval_deny":          "Refuser (n / 3)",
		"quota_error_advice":     "Quota du modèle épuisé ou compte restreint (%s). Changez de modèle avec /models.",
		"lang_switched":          "Langue changée en : %s (%s)",
		"goodbye":                "Au revoir !",
		"cmd_trust":              "Faire confiance aux paramètres du projet de l'espace de travail actuel ou révoquer la confiance",
		"trust_status_trusted":   "L'espace de travail %s est approuvé : ses paramètres de projet peuvent assouplir ou restreindre les permissions.",
		"trust_status_untrusted": "L'espace de travail %s n'est pas approuvé : ses paramètres de projet ne peuvent que restreindre les permissions, jamais les assouplir, tant que vous ne l'approuvez pas avec /trust.",
		"trust_allowed":          "Espace de travail %s approuvé : ses paramètres de projet s'appliquent désormais pleinement.",
		"trust_revoked":          "Confiance révoquée pour %s : ses paramètres de projet ne peuvent que restreindre les permissions.",
		"trust_action_allow":     "autoriser — approuver cet espace de travail pour que ses paramètres assouplissent les permissions",
		"trust_action_revoke":    "révoquer — les paramètres du projet ne peuvent que restreindre les permissions",

		"max_tool_calls_reached":     "Limite d'appels d'outils atteinte (%d) pour ce tour.",
		"models_cache_refreshed":     "Cache des modèles actualisé : %d fournisseur(s), %d modèles",
		"models_cache_refresh_label": "Actualiser le cache des modèles",
	},
	"de": {
		"welcome_hint":           "Nachricht eingeben zum Starten, / für Befehle, Strg+C zum Abbrechen.",
		"thinking":               "Denke nach...",
		"approval_title":         "Werkzeug-Freigabe: %s",
		"approval_once":          "Einmal erlauben (y / 1)",
		"approval_session":       "Für diese Sitzung erlauben (a / 2)",
		"approval_deny":          "Ablehnen (n / 3)",
		"quota_error_advice":     "Modellkontingent erschöpft oder Konto eingeschränkt (%s). Mit /models ein anderes Modell wählen.",
		"lang_switched":          "Sprache geändert zu: %s (%s)",
		"goodbye":                "Auf Wiedersehen!",
		"cmd_trust":              "Projekteinstellungen des aktuellen Arbeitsbereichs vertrauen oder Vertrauen entziehen",
		"trust_status_trusted":   "Arbeitsbereich %s ist vertrauenswürdig: Projekteinstellungen dürfen Berechtigungen lockern oder verschärfen.",
		"trust_status_untrusted": "Arbeitsbereich %s ist nicht vertrauenswürdig: Projekteinstellungen dürfen Berechtigungen nur verschärfen, nie lockern, bis Sie ihm mit /trust vertrauen.",
		"trust_allowed":          "Arbeitsbereich %s vertraut: Projekteinstellungen gelten jetzt vollständig.",
		"trust_revoked":          "Vertrauen für %s entzogen: Projekteinstellungen dürfen Berechtigungen nur verschärfen.",
		"trust_action_allow":     "erlauben — diesem Arbeitsbereich vertrauen, damit Projekteinstellungen Berechtigungen lockern dürfen",
		"trust_action_revoke":    "entziehen — Projekteinstellungen dürfen Berechtigungen nur verschärfen",

		"max_tool_calls_reached":     "Maximale Werkzeugaufruf-Grenze (%d) für diesen Zug erreicht.",
		"models_cache_refreshed":     "Modell-Cache aktualisiert: %d Anbieter, %d Modelle",
		"models_cache_refresh_label": "Modell-Cache aktualisieren",
	},
	"pt": {
		"welcome_hint":           "Digite uma mensagem para começar, / para comandos, Ctrl+C para cancelar.",
		"thinking":               "Pensando...",
		"approval_title":         "Aprovação de ferramenta: %s",
		"approval_once":          "Permitir uma vez (y / 1)",
		"approval_session":       "Permitir nesta sessão (a / 2)",
		"approval_deny":          "Negar (n / 3)",
		"quota_error_advice":     "Cota do modelo esgotada ou conta restrita (%s). Troque de modelo com /models.",
		"lang_switched":          "Idioma alterado para: %s (%s)",
		"goodbye":                "Até logo!",
		"cmd_trust":              "Confiar nas configurações do projeto do espaço de trabalho atual ou revogar a confiança",
		"trust_status_trusted":   "O espaço de trabalho %s é confiável: suas configurações de projeto podem relaxar ou restringir permissões.",
		"trust_status_untrusted": "O espaço de trabalho %s não é confiável: suas configurações de projeto só podem restringir permissões, nunca relaxá-las, até você confiar nele com /trust.",
		"trust_allowed":          "Espaço de trabalho %s confiável: suas configurações de projeto agora se aplicam por completo.",
		"trust_revoked":          "Confiança revogada para %s: suas configurações de projeto só podem restringir permissões.",
		"trust_action_allow":     "permitir — confiar neste espaço de trabalho para que suas configurações relaxem permissões",
		"trust_action_revoke":    "revogar — as configurações do projeto só podem restringir permissões",

		"max_tool_calls_reached":     "Limite de chamadas de ferramentas atingido (%d) para este turno.",
		"models_cache_refreshed":     "Cache de modelos atualizado: %d provedor(es), %d modelos",
		"models_cache_refresh_label": "Atualizar cache de modelos",
	},
	"ru": {
		"welcome_hint":           "Введите сообщение для начала, / для команд, Ctrl+C для отмены.",
		"thinking":               "Думаю...",
		"approval_title":         "Подтверждение инструмента: %s",
		"approval_once":          "Разрешить один раз (y / 1)",
		"approval_session":       "Разрешить в этой сессии (a / 2)",
		"approval_deny":          "Запретить (n / 3)",
		"quota_error_advice":     "Квота модели исчерпана или аккаунт ограничен (%s). Переключите модель командой /models.",
		"lang_switched":          "Язык изменён на: %s (%s)",
		"goodbye":                "До свидания!",
		"cmd_trust":              "Доверять настройкам проекта текущего рабочего каталога или отозвать доверие",
		"trust_status_trusted":   "Рабочий каталог %s доверен: настройки проекта могут как смягчать, так и ужесточать разрешения.",
		"trust_status_untrusted": "Рабочий каталог %s не доверен: настройки проекта могут только ужесточать разрешения, но не смягчать их, пока вы не доверитесь ему через /trust.",
		"trust_allowed":          "Рабочий каталог %s добавлен в доверенные: настройки проекта теперь применяются полностью.",
		"trust_revoked":          "Доверие к %s отозвано: настройки проекта могут только ужесточать разрешения.",
		"trust_action_allow":     "разрешить — доверять этому рабочему каталогу, чтобы настройки проекта могли смягчать разрешения",
		"trust_action_revoke":    "отозвать — настройки проекта могут только ужесточать разрешения",

		"max_tool_calls_reached":     "Достигнут предел вызовов инструментов (%d) для этого хода.",
		"models_cache_refreshed":     "Кэш моделей обновлён (провайдеров: %d, моделей: %d)",
		"models_cache_refresh_label": "Обновить кэш моделей",
	},
	"ar": {
		"welcome_hint":           "اكتب رسالة للبدء، / للأوامر، Ctrl+C للإلغاء.",
		"thinking":               "جارٍ التفكير...",
		"approval_title":         "تأكيد إذن الأداة: %s",
		"approval_once":          "السماح مرة واحدة (y / 1)",
		"approval_session":       "السماح لهذه الجلسة (a / 2)",
		"approval_deny":          "رفض (n / 3)",
		"quota_error_advice":     "نفدت حصة النموذج أو الحساب مقيد (%s). استخدم /models للتبديل إلى نموذج آخر.",
		"lang_switched":          "تم تغيير اللغة إلى: %s (%s)",
		"goodbye":                "وداعاً!",
		"cmd_trust":              "الوثوق بإعدادات مشروع مساحة العمل الحالية أو إلغاء الثقة",
		"trust_status_trusted":   "مساحة العمل %s موثوقة: يمكن لإعدادات مشروعها تخفيف الأذونات أو تشديدها.",
		"trust_status_untrusted": "مساحة العمل %s غير موثوقة: يمكن لإعدادات مشروعها تشديد الأذونات فقط دون تخفيفها، حتى تثق بها عبر /trust.",
		"trust_allowed":          "تم الوثوق بمساحة العمل %s: تُطبَّق إعدادات المشروع الآن بالكامل.",
		"trust_revoked":          "تم إلغاء الثقة في %s: يمكن لإعدادات المشروع تشديد الأذونات فقط.",
		"trust_action_allow":     "السماح — الوثوق بمساحة العمل هذه لتتمكن إعدادات مشروعها من تخفيف الأذونات",
		"trust_action_revoke":    "إلغاء — إعدادات المشروع يمكنها تشديد الأذونات فقط",

		"max_tool_calls_reached":     "تم الوصول إلى الحد الأقصى لاستدعاءات الأداة (%d) لهذا الدور.",
		"models_cache_refreshed":     "تم تحديث ذاكرة النماذج المؤقتة: %d مزوّد، %d نموذج",
		"models_cache_refresh_label": "تحديث ذاكرة النماذج المؤقتة",
	},
	"hi": {
		"welcome_hint":           "शुरू करने के लिए संदेश लिखें, कमांड के लिए /, रद्द करने के लिए Ctrl+C।",
		"thinking":               "सोच रहा है...",
		"approval_title":         "टूल अनुमति पुष्टि: %s",
		"approval_once":          "एक बार अनुमति दें (y / 1)",
		"approval_session":       "इस सत्र के लिए अनुमति दें (a / 2)",
		"approval_deny":          "अस्वीकार करें (n / 3)",
		"quota_error_advice":     "मॉडल कोटा समाप्त हो गया या खाता प्रतिबंधित है (%s)। /models से दूसरा मॉडल चुनें।",
		"lang_switched":          "भाषा बदली गई: %s (%s)",
		"goodbye":                "अलविदा!",
		"cmd_trust":              "वर्तमान वर्कस्पेस की प्रोजेक्ट सेटिंग्स पर भरोसा करें या भरोसा हटाएँ",
		"trust_status_trusted":   "वर्कस्पेस %s विश्वस्त है: इसकी प्रोजेक्ट सेटिंग्स अनुमतियों को ढीला या सख्त कर सकती हैं।",
		"trust_status_untrusted": "वर्कस्पेस %s अविश्वस्त है: इसकी प्रोजेक्ट सेटिंग्स अनुमतियों को केवल सख्त कर सकती हैं, ढीला नहीं, जब तक आप /trust से इस पर भरोसा न करें।",
		"trust_allowed":          "वर्कस्पेस %s विश्वस्त किया गया: इसकी प्रोजेक्ट सेटिंग्स अब पूरी तरह लागू होती हैं।",
		"trust_revoked":          "%s का भरोसा हटाया गया: इसकी प्रोजेक्ट सेटिंग्स अनुमतियों को केवल सख्त कर सकती हैं।",
		"trust_action_allow":     "अनुमति दें — इस वर्कस्पेस पर भरोसा करें ताकि इसकी प्रोजेक्ट सेटिंग्स अनुमतियाँ ढीली कर सकें",
		"trust_action_revoke":    "हटाएँ — प्रोजेक्ट सेटिंग्स केवल अनुमतियाँ सख्त कर सकती हैं",

		"max_tool_calls_reached":     "इस टर्न के लिए टूल कॉल सीमा (%d) तक पहुँच गई।",
		"models_cache_refreshed":     "मॉडल कैश रीफ़्रेश किया गया: %d प्रदाता, %d मॉडल",
		"models_cache_refresh_label": "मॉडल कैश रीफ़्रेश करें",
	},
}

// T looks up a localized string for lang and key, falling back to English then zh-CN then key.
func T(lang, key string, args ...any) string {
	norm := NormalizeLang(lang)
	tmpl, ok := catalog[norm][key]
	if !ok {
		tmpl, ok = catalog["en"][key]
	}
	if !ok {
		tmpl, ok = catalog[DefaultLang][key]
	}
	if !ok {
		tmpl = key
	}
	if len(args) > 0 {
		return fmt.Sprintf(tmpl, args...)
	}
	return tmpl
}
