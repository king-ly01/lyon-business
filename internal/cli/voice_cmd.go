package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/desktop"
	"github.com/king-ly01/lyon-business/internal/ui"
	"github.com/king-ly01/lyon-business/internal/voice"
)

func (a *app) voiceEndpoint() *voice.Endpoint {
	base := strings.TrimSpace(a.profile.BaseURL)
	modelName := strings.TrimSpace(a.profile.Model)
	if a.engine != nil {
		if m := strings.TrimSpace(a.engine.CurrentModel()); m != "" {
			modelName = m
		}
	}
	if base == "" && modelName == "" {
		return nil
	}
	return &voice.Endpoint{
		BaseURL: base,
		APIKey:  strings.TrimSpace(config.ResolveAPIKey(a.profile)),
		Model:   modelName,
		API:     effectiveAPI(a.profile, modelName),
	}
}

func (a *app) finishVoiceTranscription(res voice.Result, cfg voice.Config) {
	polished := ""
	if res.Polished {
		polished = " · 精校"
	}
	badge := fmt.Sprintf("✓ 语音识别 [%s · %.1fs · %dms%s]",
		res.DetectedLanguage, float64(res.AudioMS)/1000.0, res.STTMS, polished)

	if cfg.ReflexEnabled {
		if intent, ok := desktop.MatchReflex(res.Text); ok {
			switch intent.Kind {
			case desktop.IntentBargeInStop:
				voice.StopSpeaking()
				fmt.Fprintf(a.stdout, "⚡ 语音打断（%s）：已停止当前播报。\n", res.Text)
				return
			case desktop.IntentExitLiveMode:
				voice.StopSpeaking()
				fmt.Fprintln(a.stdout, "✓ 已退出连续实时语音对话。")
				return
			default:
				out, err := desktop.ExecuteReflex(intent)
				if err != nil {
					ui.PrintError(a.stderr, fmt.Sprintf("反射执行失败（%s）：%v", res.Text, err))
					return
				}
				fmt.Fprintf(a.stdout, "⚡ 反射执行 [%dms]（%s）：%s\n", out.ElapsedMS, res.Text, out.Summary)
				if cfg.SpeakReplies {
					voice.SpeakAsync(out.Summary)
				}
				return
			}
		}
	}

	if cfg.AutoSend {
		fmt.Fprintln(a.stdout, badge)
		a.runAgentTurn(res.Text)
		return
	}
	fmt.Fprintf(a.stdout, "%s · 已填入输入框（按 Enter 发送；/voice autosend on 或 /voice live 可免提直发）\n", badge)
	if a.nextDraft != "" && !strings.HasSuffix(a.nextDraft, " ") {
		a.nextDraft += " "
	}
	a.nextDraft += res.Text
}

func (a *app) cmdDesktop(arg string) {
	trimmed := strings.TrimSpace(arg)
	sub, rest, _ := strings.Cut(trimmed, " ")
	subLow := strings.ToLower(strings.TrimSpace(sub))
	rest = strings.TrimSpace(rest)

	switch subLow {
	case "", "status", "observe":
		incImg := strings.EqualFold(rest, "--image") || strings.EqualFold(rest, "image")
		obs := desktop.ObserveScreen(incImg)
		chg := "画面无变化"
		if obs.FrameChanged {
			chg = "画面已更新"
		}
		fmt.Fprintf(a.stdout, "Lyonfall 原生桌面感知 [%s · frame #%d · %s · %dms]\n", obs.Platform, obs.FrameSeq, chg, obs.ElapsedMS)
		fmt.Fprintln(a.stdout, obs.UISummary)
		if obs.ScreenshotPath != "" {
			fmt.Fprintf(a.stdout, "截图已保存：%s\n", obs.ScreenshotPath)
		}
		fmt.Fprintln(a.stdout, "子命令：/desktop windows · /desktop observe [image] · /desktop reflex <口语指令> · /desktop note <内容>")
	case "windows", "list":
		wins := desktop.ListWindows()
		if len(wins) == 0 {
			fmt.Fprintln(a.stdout, "未检测到可见桌面窗口（无头 SSH 环境正常）。")
			return
		}
		fmt.Fprintf(a.stdout, "可见桌面窗口（共 %d 个）：\n", len(wins))
		for i, w := range wins {
			if i >= 20 {
				break
			}
			fmt.Fprintf(a.stdout, "  %d. [%s] %s\n", w.Index, w.Process, w.Title)
		}
	case "note":
		if rest == "" {
			fmt.Fprintf(a.stdout, "本地笔记路径：%s（用法：/desktop note <内容>）\n", desktop.NotesFilePath())
			return
		}
		p, err := desktop.SaveLocalNote(rest)
		if err != nil {
			ui.PrintError(a.stderr, err.Error())
			return
		}
		fmt.Fprintf(a.stdout, "✓ 已保存笔记到 %s：%s\n", p, rest)
	case "reflex":
		if rest == "" {
			fmt.Fprintln(a.stdout, "用法：/desktop reflex <自然语言指令>（如：往下翻一页 / 列出窗口 / 看看屏幕 / 记一下 明天开会）")
			return
		}
		if intent, ok := desktop.MatchReflex(rest); ok {
			out, err := desktop.ExecuteReflex(intent)
			if err != nil {
				ui.PrintError(a.stderr, err.Error())
				return
			}
			fmt.Fprintf(a.stdout, "⚡ 反射执行 [%dms]：%s\n", out.ElapsedMS, out.Summary)
		} else {
			fmt.Fprintf(a.stdout, "「%s」不属于本地毫秒反射规则，将交由 Lyon 智能体规划执行。\n", rest)
		}
	default:
		if intent, ok := desktop.MatchReflex(trimmed); ok {
			out, err := desktop.ExecuteReflex(intent)
			if err != nil {
				ui.PrintError(a.stderr, err.Error())
				return
			}
			fmt.Fprintf(a.stdout, "⚡ 反射执行 [%dms]：%s\n", out.ElapsedMS, out.Summary)
			return
		}
		fmt.Fprintln(a.stdout, "用法：/desktop [windows | observe [image] | reflex <口语指令> | note <内容>]")
	}
}

func (a *app) selectVoiceModelInteractive(cfg *voice.Config) bool {
	if a.term == nil || !a.term.TTY() {
		fmt.Fprintln(a.stdout, "首次启用语音，请先选择语音模型来源：")
		fmt.Fprintln(a.stdout, "  1. 本地原生小模型（离线免费）：/voice use-local sensevoice-small")
		fmt.Fprintln(a.stdout, "  2. 外部语音模型（来自 /connect）：/voice use-external <profile>")
		return false
	}
	sourceItems := []ui.SelectItem{
		{
			Label:       "本地原生小模型（推荐 · 离线免费）",
			Value:       "local",
			Description: "SenseVoice-Small (156 MiB · 中/英/日/韩/粤极速) / Whisper 99+ 语种",
			Selected:    strings.EqualFold(cfg.Source, "local"),
		},
		{
			Label:       "外部云端语音模型（来自 /connect）",
			Value:       "external",
			Description: "从 /connect 已接入的供应商与模型中选用（或跳转 /connect 接入新模型）",
			Selected:    strings.EqualFold(cfg.Source, "external"),
		},
	}
	_, chosen, canceled, err := a.term.SelectOne("选择语音模型来源", sourceItems, false)
	if canceled || err != nil {
		return false
	}
	if chosen.Value == "local" {
		return a.selectLocalVoiceModel(cfg)
	}
	return a.selectExternalVoiceModel(cfg)
}

func (a *app) selectLocalVoiceModel(cfg *voice.Config) bool {
	_, _, binOK := voice.SherpaBinPath()
	items := make([]ui.SelectItem, 0, len(voice.NativeModels))
	for _, spec := range voice.NativeModels {
		_, modOK := voice.NativeModelDir(spec.ID)
		st := "将自动下载"
		if binOK && modOK {
			st = "已安装"
		}
		items = append(items, ui.SelectItem{
			Label:       spec.ID,
			Value:       spec.ID,
			Description: fmt.Sprintf("[%s · ~%d MiB] %s", st, spec.SizeMB, spec.Label),
			Selected:    strings.EqualFold(cfg.NativeModel, spec.ID),
		})
	}
	_, chosen, canceled, err := a.term.SelectOne("选择本地原生语音小模型", items, false)
	if canceled || err != nil || chosen.Value == "" {
		return false
	}
	return a.applyLocalVoiceModel(cfg, chosen.Value)
}

func (a *app) applyLocalVoiceModel(cfg *voice.Config, id string) bool {
	spec, ok := voice.FindNativeSpec(id)
	if !ok {
		ui.PrintError(a.stderr, "未知本地原生模型："+id+"（可选：sensevoice-small | whisper-base | whisper-turbo）")
		return false
	}
	cfg.Source = "local"
	cfg.NativeModel = spec.ID
	_ = voice.SaveConfig(*cfg)
	_, _, binOK := voice.SherpaBinPath()
	_, modOK := voice.NativeModelDir(spec.ID)
	if binOK && modOK {
		fmt.Fprintf(a.stdout, "✓ 已切换本地原生语音小模型 [%s]（已就绪，离线可用）。\n", spec.ID)
		return true
	}
	fmt.Fprintf(a.stdout, "正在下载本地原生语音小模型 [%s]（约 %d MiB，优先从你的 Gitee / GitHub 镜像拉取，一次下载永久离线可用）…\n", spec.ID, spec.SizeMB)
	_, _, dir, err := voice.EnsureNativeModelInstalled(context.Background(), spec.ID)
	if err != nil {
		ui.PrintError(a.stderr, err.Error())
		return false
	}
	fmt.Fprintf(a.stdout, "✓ 本地原生语音小模型 [%s] 已就绪：%s\n", spec.ID, dir)
	return true
}

func (a *app) selectExternalVoiceModel(cfg *voice.Config) bool {
	pf, _ := config.LoadProfiles()
	type entry struct {
		key     string
		label   string
		desc    string
		isVoice bool
	}
	var entries []entry
	if pf != nil {
		for _, p := range pf.Profiles {
			low := strings.ToLower(p.Model)
			isV := strings.Contains(low, "whisper") || strings.Contains(low, "transcrib") ||
				strings.Contains(low, "sensevoice") || strings.Contains(low, "audio") ||
				strings.Contains(low, "gemini") || strings.Contains(low, "gpt-4o")
			entries = append(entries, entry{
				key:     p.Name,
				label:   p.Model,
				desc:    fmt.Sprintf("%s · %s", p.Name, p.BaseURL),
				isVoice: isV,
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].isVoice != entries[j].isVoice {
			return entries[i].isVoice
		}
		return entries[i].key < entries[j].key
	})
	items := make([]ui.SelectItem, 0, len(entries)+1)
	for _, e := range entries {
		items = append(items, ui.SelectItem{
			Label:       e.label,
			Value:       e.key,
			Description: e.desc,
			Selected:    cfg.ExternalProfile == e.key,
		})
	}
	items = append(items, ui.SelectItem{
		Label:       "+ 前往 /connect 接入新的外部供应商/模型",
		Value:       "__connect__",
		Description: "所有外部模型统一在 /connect 接入，接完后回到 /voice model 即可选用",
	})
	_, chosen, canceled, err := a.term.SelectOne("选择外部语音模型（来自 /connect）", items, false)
	if canceled || err != nil || chosen.Value == "" {
		return false
	}
	if chosen.Value == "__connect__" {
		fmt.Fprintln(a.stdout, "正在打开 `/connect` 接入外部模型（接入完成后运行 `/voice model` 即可选用）…")
		a.cmdConnect()
		return false
	}
	return a.applyExternalVoiceModel(cfg, chosen.Value)
}

func (a *app) applyExternalVoiceModel(cfg *voice.Config, profileKey string) bool {
	pf, err := config.LoadProfiles()
	if err != nil || pf == nil {
		ui.PrintError(a.stderr, "未读取到 /connect 配置，请先运行 `/connect` 接入外部模型。")
		return false
	}
	profName, overrideModel, _ := strings.Cut(strings.TrimSpace(profileKey), "/")
	var matched config.Profile
	found := false
	for _, p := range pf.Profiles {
		if p.Name == profName {
			matched = p
			found = true
			break
		}
	}
	if !found {
		ui.PrintError(a.stderr, fmt.Sprintf("未在 /connect 中找到模型 %s（请先通过 /connect 接入）", profileKey))
		return false
	}
	modelName := matched.Model
	if overrideModel != "" {
		modelName = overrideModel
	}
	cfg.Source = "external"
	cfg.ExternalProfile = strings.TrimSpace(profileKey)
	cfg.Model = modelName
	cfg.BaseURL = ""
	cfg.APIKey = ""
	cfg.Backend = "auto"
	_ = voice.SaveConfig(*cfg)
	fmt.Fprintf(a.stdout, "✓ 已选用 /connect 外部语音模型：%s（%s · 外部不可用时自动回落本地小模型）。\n", cfg.ExternalProfile, modelName)
	return true
}

func (a *app) cmdVoice(arg string) {
	trimmed := strings.TrimSpace(arg)
	sub, rest, _ := strings.Cut(trimmed, " ")
	subLow := strings.ToLower(strings.TrimSpace(sub))
	rest = strings.TrimSpace(rest)
	cfg := voice.LoadConfig()

	switch subLow {
	case "":
		if cfg.NeedsInitialSetup() {
			if !a.selectVoiceModelInteractive(&cfg) {
				return
			}
		}
		if strings.EqualFold(cfg.Source, "local") {
			nid := voice.PreferredNativeModelID(cfg)
			_, _, binOK := voice.SherpaBinPath()
			_, modOK := voice.NativeModelDir(nid)
			if !binOK || !modOK {
				if !a.applyLocalVoiceModel(&cfg, nid) {
					return
				}
			}
		}
		a.runLiveVoiceCapture(cfg)
	case "choose":
		switch strings.ToLower(rest) {
		case "local":
			a.selectLocalVoiceModel(&cfg)
		case "external":
			a.selectExternalVoiceModel(&cfg)
		default:
			a.selectVoiceModelInteractive(&cfg)
		}
	case "use-local", "setup", "install":
		target := strings.ToLower(strings.TrimSpace(rest))
		if target == "" {
			target = voice.PreferredNativeModelID(cfg)
		}
		a.applyLocalVoiceModel(&cfg, target)
	case "use-external":
		if rest == "" || rest == "__connect__" {
			fmt.Fprintln(a.stdout, "正在打开 `/connect` 接入外部模型（接入完成后运行 `/voice model` 即可选用）…")
			a.cmdConnect()
			return
		}
		a.applyExternalVoiceModel(&cfg, rest)
	case "lang", "language":
		if rest == "" {
			if a.term != nil && a.term.TTY() {
				cur := voice.NormalizeLanguage(cfg.Language)
				items := make([]ui.SelectItem, 0, len(voice.Languages))
				for _, p := range voice.Languages {
					items = append(items, ui.SelectItem{
						Label:       p.Code,
						Value:       p.Code,
						Description: p.Description,
						Selected:    strings.EqualFold(p.Code, cur),
					})
				}
				_, item, canceled, err := a.term.SelectOne("/voice lang", items, false)
				if canceled || err != nil || item.Value == "" {
					return
				}
				rest = item.Value
			} else {
				fmt.Fprintf(a.stdout, "当前语音语言：%s（用法：/voice lang auto|zh|en|ja|ko|fr|de|es|...）\n", cfg.LangBadge())
				return
			}
		}
		norm := voice.NormalizeLanguage(rest)
		if !voice.IsValidLanguageCode(norm) {
			ui.PrintError(a.stderr, fmt.Sprintf("无效的语言代码：%s（示例：auto / zh / en / ja / ko / fr / de / es / ru）", rest))
			return
		}
		cfg.Language = norm
		if err := voice.SaveConfig(cfg); err != nil {
			ui.PrintError(a.stderr, err.Error())
			return
		}
		fmt.Fprintf(a.stdout, "已设置语音识别语言：%s\n", cfg.LangBadge())
	case "translate":
		if rest == "" {
			label := "关闭（保留原语种）"
			if cfg.TranslateTo != "" {
				label = cfg.TranslateTo
			}
			fmt.Fprintf(a.stdout, "语音翻译目标：%s（用法：/voice translate off|zh|en|<lang>）\n", label)
			return
		}
		low := strings.ToLower(rest)
		if low == "off" || low == "none" || low == "0" || low == "false" {
			cfg.TranslateTo = ""
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已关闭语音翻译（保持说话原语种输出）。")
			return
		}
		norm := voice.NormalizeLanguage(rest)
		if !voice.IsValidLanguageCode(norm) || norm == "auto" {
			ui.PrintError(a.stderr, "无效的目标语言："+rest)
			return
		}
		cfg.TranslateTo = norm
		_ = voice.SaveConfig(cfg)
		fmt.Fprintf(a.stdout, "已开启语音翻译目标：%s\n", cfg.LangBadge())
	case "autosend":
		switch strings.ToLower(rest) {
		case "", "status":
			mode := "关闭（填入输入框待确认）"
			if cfg.AutoSend {
				mode = "开启（识别后直接发送）"
			}
			fmt.Fprintf(a.stdout, "语音自动发送：%s（用法：/voice autosend on|off）\n", mode)
		case "on", "1", "true":
			cfg.AutoSend = true
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已开启语音自动发送：识别完成后直接发送消息。")
		case "off", "0", "false":
			cfg.AutoSend = false
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已关闭语音自动发送：识别完成后填入输入框，按 Enter 发送。")
		default:
			fmt.Fprintln(a.stdout, "用法：/voice autosend on|off")
		}
	case "polish":
		switch strings.ToLower(rest) {
		case "", "status":
			state := "关闭"
			if cfg.Polish {
				state = "开启"
			}
			fmt.Fprintf(a.stdout, "语音二阶段代码术语精校：%s（用法：/voice polish on|off）\n", state)
		case "on", "1", "true":
			cfg.Polish = true
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已开启语音二阶段代码术语精校（注意：开启后识别文字将发送至当前聊天模型精校，严格保留原语种与原意）。")
		case "off", "0", "false":
			cfg.Polish = false
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已关闭语音二阶段精校（直出 STT 原始转写）。")
		default:
			fmt.Fprintln(a.stdout, "用法：/voice polish on|off")
		}
	case "vad":
		low := strings.ToLower(rest)
		switch {
		case low == "on" || low == "true":
			cfg.VADAutoStop = true
			_ = voice.SaveConfig(cfg)
			fmt.Fprintf(a.stdout, "已开启语音停顿自动结束（静音 %dms）。\n", cfg.VADSilenceMS)
		case low == "off" || low == "false":
			cfg.VADAutoStop = false
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已关闭语音停顿自动结束（需手动按 Enter/Alt+V 结束）。")
		case rest != "":
			ms, err := strconv.Atoi(rest)
			if err != nil {
				fmt.Fprintln(a.stdout, "用法：/voice vad on|off|<ms>")
				return
			}
			cfg.VADAutoStop = true
			cfg.VADSilenceMS = max(600, min(6000, ms))
			_ = voice.SaveConfig(cfg)
			fmt.Fprintf(a.stdout, "已设置停顿自动结束时长：%dms。\n", cfg.VADSilenceMS)
		default:
			state := "关"
			if cfg.VADAutoStop {
				state = "开"
			}
			fmt.Fprintf(a.stdout, "VAD 自动结束：%s（%dms，用法：/voice vad on|off|<ms>）\n", state, cfg.VADSilenceMS)
		}
	case "backend":
		low := strings.ToLower(rest)
		if low == "auto" || low == "local" || low == "native" || low == "external" || low == "multimodal" {
			cfg.Backend = low
			_ = voice.SaveConfig(cfg)
			fmt.Fprintf(a.stdout, "已设置语音识别策略：%s\n", cfg.Backend)
		} else {
			fmt.Fprintf(a.stdout, "当前策略：%s（可选：auto | local | external | multimodal）\n", cfg.Backend)
		}
	case "model", "models":
		if rest == "" {
			if a.term != nil && a.term.TTY() {
				a.selectVoiceModelInteractive(&cfg)
				return
			}
			activeNative := voice.PreferredNativeModelID(cfg)
			_, _, binOK := voice.SherpaBinPath()
			fmt.Fprintln(a.stdout, "【本地原生小模型】（离线免费 · 零 API Key）：")
			for _, spec := range voice.NativeModels {
				_, ready := voice.NativeModelDir(spec.ID)
				status := "未安装"
				if binOK && ready {
					status = "已安装"
				}
				mark := " "
				if strings.EqualFold(cfg.Source, "local") && spec.ID == activeNative {
					mark = "▸"
				}
				fmt.Fprintf(a.stdout, "  %s %-17s [%s] ~%d MiB · %s\n", mark, spec.ID, status, spec.SizeMB, spec.Label)
			}
			fmt.Fprintln(a.stdout, "【外部云端模型】（统一由 /connect 接入）：")
			if pf, err := config.LoadProfiles(); err == nil && pf != nil && len(pf.Profiles) > 0 {
				sorted := append([]config.Profile(nil), pf.Profiles...)
				sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
				for _, p := range sorted {
					mark := " "
					if strings.EqualFold(cfg.Source, "external") && cfg.ExternalProfile == p.Name {
						mark = "▸"
					}
					fmt.Fprintf(a.stdout, "  %s %s (%s · %s)\n", mark, p.Name, p.Model, p.BaseURL)
				}
			} else {
				fmt.Fprintln(a.stdout, "  暂无已接入模型，请运行 /connect 接入后即可在此查看选用。")
			}
			fmt.Fprintln(a.stdout, "切换用法：/voice use-local <模型名>  或  /voice use-external <profile>")
			return
		}
		if _, ok := voice.FindNativeSpec(rest); ok {
			a.applyLocalVoiceModel(&cfg, rest)
		} else {
			a.applyExternalVoiceModel(&cfg, rest)
		}
	case "glossary":
		gcmd, gval, _ := strings.Cut(rest, " ")
		switch strings.ToLower(strings.TrimSpace(gcmd)) {
		case "", "list":
			list := voice.LoadGlossary()
			if len(list) == 0 {
				fmt.Fprintln(a.stdout, "自定义语音热词表为空（用法：/voice glossary add 词1,词2）")
			} else {
				fmt.Fprintf(a.stdout, "自定义语音热词（%d 项）：%s\n", len(list), strings.Join(list, " · "))
			}
		case "add":
			if strings.TrimSpace(gval) == "" {
				fmt.Fprintln(a.stdout, "用法：/voice glossary add 词1,词2")
				return
			}
			n, err := voice.AddGlossaryTerms(gval)
			if err != nil {
				ui.PrintError(a.stderr, err.Error())
				return
			}
			fmt.Fprintf(a.stdout, "已新增 %d 条语音热词（将自动注入 STT 上下文提升识别精度）。\n", n)
		case "clear":
			if err := voice.ClearGlossary(); err != nil {
				ui.PrintError(a.stderr, err.Error())
				return
			}
			fmt.Fprintln(a.stdout, "已清空自定义语音热词表。")
		default:
			fmt.Fprintln(a.stdout, "用法：/voice glossary [list | add 词1,词2 | clear]")
		}
	case "live":
		low := strings.ToLower(rest)
		if low == "off" || low == "0" || low == "false" || low == "stop" {
			voice.StopSpeaking()
			fmt.Fprintln(a.stdout, "✓ 已关闭免提连续实时语音对话。")
			return
		}
		if cfg.NeedsInitialSetup() {
			cfg.Source = "local"
			_ = voice.SaveConfig(cfg)
		}
		if strings.EqualFold(cfg.Source, "local") {
			nid := voice.PreferredNativeModelID(cfg)
			_, _, binOK := voice.SherpaBinPath()
			_, modOK := voice.NativeModelDir(nid)
			if !binOK || !modOK {
				if !a.applyLocalVoiceModel(&cfg, nid) {
					return
				}
			}
		}
		a.runContinuousVoiceLive(cfg)
	case "speak", "tts":
		switch strings.ToLower(rest) {
		case "", "status":
			st := "关闭"
			if cfg.SpeakReplies {
				st = "开启（精简 1-2 句播报）"
			}
			fmt.Fprintf(a.stdout, "语音结果播报（TTS）：%s（用法：/voice speak on|off|stop）\n", st)
		case "on", "1", "true":
			cfg.SpeakReplies = true
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已开启低延迟原生语音播报（仅播报 1-2 句核心结论，随时可打断静音）。")
		case "off", "0", "false":
			cfg.SpeakReplies = false
			_ = voice.SaveConfig(cfg)
			voice.StopSpeaking()
			fmt.Fprintln(a.stdout, "已关闭语音播报。")
		case "stop", "mute":
			voice.StopSpeaking()
			fmt.Fprintln(a.stdout, "已静音当前语音播报。")
		default:
			fmt.Fprintln(a.stdout, "用法：/voice speak on|off|stop")
		}
	case "reflex":
		switch strings.ToLower(rest) {
		case "", "status":
			st := "关闭"
			if cfg.ReflexEnabled {
				st = "开启"
			}
			fmt.Fprintf(a.stdout, "Lyonfall 本地毫秒反射：%s（用法：/voice reflex on|off）\n", st)
		case "on", "1", "true":
			cfg.ReflexEnabled = true
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已开启本地毫秒反射：口语控制指令（翻页/缩放/笔记/看屏/停一下）<10ms 直达。")
		case "off", "0", "false":
			cfg.ReflexEnabled = false
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已关闭本地反射。")
		default:
			fmt.Fprintln(a.stdout, "用法：/voice reflex on|off")
		}
	case "subtitles", "stream":
		switch strings.ToLower(rest) {
		case "", "status":
			st := "关闭"
			if cfg.StreamingSubtitles {
				st = "开启"
			}
			fmt.Fprintf(a.stdout, "边说边出实时字幕：%s（用法：/voice subtitles on|off）\n", st)
		case "on", "1", "true":
			cfg.StreamingSubtitles = true
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已开启边说边出实时字幕。")
		case "off", "0", "false":
			cfg.StreamingSubtitles = false
			_ = voice.SaveConfig(cfg)
			fmt.Fprintln(a.stdout, "已关闭实时字幕预览。")
		default:
			fmt.Fprintln(a.stdout, "用法：/voice subtitles on|off")
		}
	case "daemon":
		switch strings.ToLower(rest) {
		case "", "status":
			fmt.Fprintf(a.stdout, "常驻热语音引擎：%s\n", voice.DaemonStatus())
		case "start", "warm":
			fmt.Fprintln(a.stdout, "正在预热启动常驻本地语音引擎…")
			port, mid, err := voice.EnsureDaemonRunning(context.Background(), cfg)
			if err != nil {
				ui.PrintError(a.stderr, err.Error())
				return
			}
			fmt.Fprintf(a.stdout, "✓ 常驻语音引擎已热启动：%s @ 127.0.0.1:%d（后续识别 0ms 重载）。\n", mid, port)
		case "stop":
			voice.StopDaemon()
			fmt.Fprintln(a.stdout, "✓ 已停止常驻本地语音引擎并释放内存。")
		case "restart":
			voice.StopDaemon()
			port, mid, err := voice.EnsureDaemonRunning(context.Background(), cfg)
			if err != nil {
				ui.PrintError(a.stderr, err.Error())
				return
			}
			fmt.Fprintf(a.stdout, "✓ 常驻语音引擎已重启：%s @ 127.0.0.1:%d。\n", mid, port)
		default:
			fmt.Fprintln(a.stdout, "用法：/voice daemon [status | start | stop | restart]")
		}
	case "config", "status", "doctor":
		fmt.Fprintf(a.stdout, "Lyon Voice 2.0 诊断：%s\n", voice.Diagnose())
		fmt.Fprintln(a.stdout, "子命令：/voice（录音）· /voice live（免提连续对话）· /voice model · /voice lang · /voice speak on|off · /voice reflex on|off · /voice subtitles on|off · /voice daemon [start|stop|status] · /voice vad <ms> · /voice glossary · /voice <音频路径>")
	default:
		full := trimmed
		if !filepath.IsAbs(full) && a.workspace != "" {
			full = filepath.Join(a.workspace, full)
		}
		data, fname, mime, audioMS, err := voice.LoadAudioFile(full)
		if err != nil {
			ui.PrintError(a.stderr, fmt.Sprintf("未找到音频文件或未知子命令：%s（%v）", trimmed, err))
			return
		}
		fmt.Fprintf(a.stdout, "◌ 正在高精度识别音频 [%s]…\n", cfg.LangBadge())
		res, err := voice.TranscribeAudioBytes(context.Background(), data, fname, mime, audioMS, cfg, a.voiceEndpoint(), a.workspace)
		if err != nil {
			ui.PrintError(a.stderr, err.Error())
			return
		}
		a.finishVoiceTranscription(res, cfg)
	}
}

func (a *app) runLiveVoiceCapture(cfg voice.Config) {
	voice.PrewarmInBackground(cfg)
	rec, err := voice.StartRecorder(cfg)
	if err != nil {
		ui.PrintError(a.stderr, err.Error())
		return
	}
	modeLabel := "填入输入框"
	if cfg.AutoSend {
		modeLabel = "自动发送"
	}
	sourceLabel := fmt.Sprintf("本地(%s)", voice.PreferredNativeModelID(cfg))
	if strings.EqualFold(cfg.Source, "external") && cfg.ExternalProfile != "" {
		sourceLabel = fmt.Sprintf("外部(%s)", cfg.ExternalProfile)
	}
	fmt.Fprintf(a.stdout, "🎙 开始语音录音（采集：%s · 语音源：%s · 语言：%s · 实时字幕：%v · 模式：%s）——说完停顿自动结束，或按 Enter / Alt+V 结束，Esc 取消。\n",
		rec.Backend(), sourceLabel, cfg.LangBadge(), cfg.StreamingSubtitles, modeLabel)

	canceled := false
	keyDone := make(chan ui.KeyEvent, 1)
	if a.term != nil && a.term.TTY() {
		restore := a.term.HoldRaw()
		defer restore()
		go func() {
			for {
				ke, kerr := a.term.ReadKey()
				if kerr != nil || ke.Kind == ui.KeyEnter || ke.Kind == ui.KeyEsc || ke.Kind == ui.KeyCtrlC || ke.Kind == ui.KeyVoice {
					select {
					case keyDone <- ke:
					default:
					}
					return
				}
			}
		}()
	}

	ticker := time.NewTicker(60 * time.Millisecond)
	defer ticker.Stop()
	tick := 0
	var partialMu sync.Mutex
	partialText := ""
	previewRunning := false
	lastPreview := time.Now()

	for {
		select {
		case ke := <-keyDone:
			if ke.Kind == ui.KeyEsc || ke.Kind == ui.KeyCtrlC {
				canceled = true
			}
			goto doneCapture
		case <-ticker.C:
			tick++
			if rec.AutoStopped() {
				goto doneCapture
			}
			if cfg.StreamingSubtitles && rec.HasSpeech() && time.Since(lastPreview) >= 450*time.Millisecond {
				partialMu.Lock()
				busy := previewRunning
				partialMu.Unlock()
				if !busy {
					snap := rec.SnapshotPCM(voice.SampleRate * 8)
					if len(snap) > 0 {
						lastPreview = time.Now()
						partialMu.Lock()
						previewRunning = true
						partialMu.Unlock()
						go func(pcm []int16) {
							ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
							defer cancel()
							txt := voice.PreviewPartialWarm(ctx, pcm, voice.SampleRate, cfg)
							partialMu.Lock()
							if txt != "" {
								partialText = txt
							}
							previewRunning = false
							partialMu.Unlock()
						}(snap)
					}
				}
			}
			if a.term != nil && a.term.InAltScreen() {
				partialMu.Lock()
				pt := partialText
				partialMu.Unlock()
				snip := ""
				if pt != "" {
					runes := []rune(pt)
					if len(runes) > 28 {
						runes = runes[len(runes)-28:]
					}
					snip = fmt.Sprintf(" · 「%s」", string(runes))
				}
				hud := fmt.Sprintf("🎙 录音中 [%s] %s %.1fs%s · Enter/Alt+V 结束 · Esc 取消",
					cfg.LangBadge(), voice.VUMeter(rec.Level(), tick), float64(rec.ElapsedMS())/1000.0, snip)
				a.term.ShowActivity(hud)
			}
		}
	}

doneCapture:
	if a.term != nil && a.term.InAltScreen() {
		a.term.ShowActivity("")
	}
	if canceled {
		rec.Cancel()
		voice.StopSpeaking()
		fmt.Fprintln(a.stdout, "已取消语音录音。")
		return
	}
	samples, err := rec.Finish()
	if err != nil {
		ui.PrintError(a.stderr, err.Error())
		return
	}
	if a.term != nil && a.term.InAltScreen() {
		a.term.ShowActivity(fmt.Sprintf("◌ 正在极速识别语音 [%s]…", cfg.LangBadge()))
	} else {
		fmt.Fprintf(a.stdout, "◌ 正在极速识别语音 [%s]…\n", cfg.LangBadge())
	}
	res, err := voice.TranscribePCM(context.Background(), samples, cfg, a.voiceEndpoint(), a.workspace)
	if a.term != nil && a.term.InAltScreen() {
		a.term.ShowActivity("")
	}
	if err != nil {
		ui.PrintError(a.stderr, err.Error())
		return
	}
	a.finishVoiceTranscription(res, cfg)
}

func (a *app) runContinuousVoiceLive(cfg voice.Config) {
	voice.PrewarmInBackground(cfg)
	fmt.Fprintf(a.stdout, "🎙 已开启免提连续实时语音（LIVE · 语言：%s · 本地反射：%v · 播报：%v）——直接说话即可，喊「停一下」打断，喊「关闭麦克风」或按 Esc 退出。\n",
		cfg.LangBadge(), cfg.ReflexEnabled, cfg.SpeakReplies)
	liveCfg := cfg
	liveCfg.AutoSend = true
	for {
		rec, err := voice.StartRecorder(liveCfg)
		if err != nil {
			ui.PrintError(a.stderr, err.Error())
			return
		}
		canceled := false
		keyDone := make(chan ui.KeyEvent, 1)
		if a.term != nil && a.term.TTY() {
			restore := a.term.HoldRaw()
			go func() {
				for {
					ke, kerr := a.term.ReadKey()
					if kerr != nil || ke.Kind == ui.KeyEsc || ke.Kind == ui.KeyCtrlC || ke.Kind == ui.KeyEnter {
						select {
						case keyDone <- ke:
						default:
						}
						return
					}
				}
			}()
			ticker := time.NewTicker(60 * time.Millisecond)
			tick := 0
			for !rec.AutoStopped() {
				select {
				case ke := <-keyDone:
					if ke.Kind == ui.KeyEsc || ke.Kind == ui.KeyCtrlC {
						canceled = true
					}
					goto liveEndOne
				case <-ticker.C:
					tick++
					if a.term.InAltScreen() {
						a.term.ShowActivity(fmt.Sprintf("🎙 LIVE [%s] %s %.1fs · Esc 退出",
							liveCfg.LangBadge(), voice.VUMeter(rec.Level(), tick), float64(rec.ElapsedMS())/1000.0))
					}
				}
			}
		liveEndOne:
			ticker.Stop()
			restore()
			if a.term.InAltScreen() {
				a.term.ShowActivity("")
			}
		} else {
			for !rec.AutoStopped() {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if canceled {
			rec.Cancel()
			voice.StopSpeaking()
			fmt.Fprintln(a.stdout, "✓ 已退出免提连续实时语音（/voice live）。")
			return
		}
		samples, err := rec.Finish()
		if err != nil {
			continue
		}
		res, err := voice.TranscribePCM(context.Background(), samples, liveCfg, a.voiceEndpoint(), a.workspace)
		if err != nil {
			continue
		}
		if intent, ok := desktop.MatchReflex(res.Text); ok && intent.Kind == desktop.IntentExitLiveMode {
			voice.StopSpeaking()
			fmt.Fprintln(a.stdout, "✓ 已退出免提连续实时语音（/voice live）。")
			return
		}
		a.finishVoiceTranscription(res, liveCfg)
	}
}
