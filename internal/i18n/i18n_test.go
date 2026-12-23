package i18n

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestAllLanguagesAndNormalization(t *testing.T) {
	langs := AllLanguages()
	if len(langs) != 12 {
		t.Fatalf("expected 12 languages, got %d", len(langs))
	}

	cases := map[string]string{
		"":        "zh-CN",
		"zh":      "zh-CN",
		"zh_CN":   "zh-CN",
		"zh-TW":   "zh-TW",
		"en-US":   "en",
		"ja_JP":   "ja",
		"ko":      "ko",
		"es-MX":   "es",
		"fr":      "fr",
		"de-DE":   "de",
		"pt-BR":   "pt",
		"ru":      "ru",
		"ar":      "ar",
		"hi":      "hi",
		"unknown": "zh-CN",
	}
	for in, want := range cases {
		if got := NormalizeLang(in); got != want {
			t.Errorf("NormalizeLang(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTranslationsAndPromptHint(t *testing.T) {
	if hint := SystemPromptHint("zh-CN"); hint != "" {
		t.Errorf("expected empty prompt hint for default lang zh-CN, got %q", hint)
	}
	for _, l := range AllLanguages() {
		advice := T(l.Code, "quota_error_advice", "quota_exhausted")
		if !strings.Contains(advice, "/models") {
			t.Errorf("quota_error_advice for %s should mention /models, got %q", l.Code, advice)
		}
		if l.Code != DefaultLang && SystemPromptHint(l.Code) == "" {
			t.Errorf("expected non-empty SystemPromptHint for %s", l.Code)
		}
	}
}

func TestTrustStringsAreDirectAndFormatCleanly(t *testing.T) {
	plain := []string{"cmd_trust", "trust_action_allow", "trust_action_revoke"}
	withWorkspace := []string{"trust_status_trusted", "trust_status_untrusted", "trust_allowed", "trust_revoked"}

	if len(catalog) != len(languages) {
		t.Fatalf("catalog has %d languages, want %d", len(catalog), len(languages))
	}
	for _, l := range AllLanguages() {
		direct, ok := catalog[l.Code]
		if !ok {
			t.Errorf("%s has no direct catalog", l.Code)
			continue
		}
		for _, key := range plain {
			tmpl, ok := direct[key]
			if !ok || strings.TrimSpace(tmpl) == "" {
				t.Errorf("%s: %s missing from the direct catalog", l.Code, key)
				continue
			}
			if strings.Contains(tmpl, "%") {
				t.Errorf("%s: %s must not contain format verbs: %q", l.Code, key, tmpl)
			}
			if got := T(l.Code, key); got != tmpl {
				t.Errorf("%s: T(%s) = %q, want the direct string %q", l.Code, key, got, tmpl)
			}
		}
		for _, key := range withWorkspace {
			tmpl, ok := direct[key]
			if !ok || strings.TrimSpace(tmpl) == "" {
				t.Errorf("%s: %s missing from the direct catalog", l.Code, key)
				continue
			}
			if n := strings.Count(tmpl, "%"); n != 1 || !strings.Contains(tmpl, "%s") {
				t.Errorf("%s: %s must contain exactly one %%s verb: %q", l.Code, key, tmpl)
				continue
			}
			got := T(l.Code, key, "/ws/demo")
			if !strings.Contains(got, "/ws/demo") || strings.Contains(got, "%!") {
				t.Errorf("%s: %s did not format cleanly: %q", l.Code, key, got)
			}
		}
		for _, pair := range [][2]string{
			{"trust_status_trusted", "trust_status_untrusted"},
			{"trust_allowed", "trust_revoked"},
			{"trust_action_allow", "trust_action_revoke"},
		} {
			if direct[pair[0]] == direct[pair[1]] {
				t.Errorf("%s: %s and %s are identical", l.Code, pair[0], pair[1])
			}
		}
	}

	if got := T("en", "trust_status_untrusted", "/ws"); !strings.Contains(got, "tighten") || !strings.Contains(got, "/trust") {
		t.Errorf("English trust_status_untrusted must explain tighten-only and point at /trust: %q", got)
	}
}

func TestToolLimitAndModelCacheStringsAreDirect(t *testing.T) {
	keys := []struct {
		key   string
		verbs int
	}{
		{"max_tool_calls_reached", 1},
		{"models_cache_refreshed", 2},
		{"models_cache_refresh_label", 0},
	}
	for _, l := range AllLanguages() {
		direct := catalog[l.Code]
		if len(direct) == 0 {
			t.Errorf("%s has no direct catalog", l.Code)
			continue
		}
		for _, k := range keys {
			tmpl, ok := direct[k.key]
			if !ok || strings.TrimSpace(tmpl) == "" {
				t.Errorf("%s: %s missing from the direct catalog", l.Code, k.key)
				continue
			}
			if l.Code != "en" && tmpl == catalog["en"][k.key] {
				t.Errorf("%s: %s is the English string: %q", l.Code, k.key, tmpl)
			}
			if strings.Count(tmpl, "%") != k.verbs || strings.Count(tmpl, "%d") != k.verbs {
				t.Errorf("%s: %s must contain exactly %d %%d verbs: %q", l.Code, k.key, k.verbs, tmpl)
				continue
			}
			if k.verbs == 0 {
				if got := T(l.Code, k.key); got != tmpl {
					t.Errorf("%s: T(%s) = %q, want the direct string %q", l.Code, k.key, got, tmpl)
				}
				continue
			}
			args, wants := []any{12, 345}, []string{"12", "345"}
			got := T(l.Code, k.key, args[:k.verbs]...)
			for _, want := range wants[:k.verbs] {
				if !strings.Contains(got, want) {
					t.Errorf("%s: %s did not format cleanly: %q", l.Code, k.key, got)
				}
			}
			if strings.Contains(got, "%") {
				t.Errorf("%s: %s left a format verb behind: %q", l.Code, k.key, got)
			}
		}
	}
}

func TestCatalogKeysAndVerbsMatchEnglish(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	verbs := regexp.MustCompile(`%%|%(\[[0-9]+\])?[+#0 -]*([0-9]+|\*)?(\.([0-9]+|\*)?)?[a-zA-Z]|%`)
	zh, en := catalog["zh-CN"], catalog["en"]
	for key := range en {
		if _, ok := zh[key]; !ok {
			t.Errorf("en has %s but zh-CN does not", key)
		}
	}
	for lang, entries := range catalog {
		for key, tmpl := range entries {
			if strings.ContainsAny(tmpl, "{}") {
				t.Errorf("%s: %s contains braces that fmt.Sprintf cannot fill: %q", lang, key, tmpl)
			}
			ref, ok := en[key]
			if !ok {
				t.Errorf("%s: %s has no English entry to compare against", lang, key)
				continue
			}
			if got, want := verbs.FindAllString(tmpl, -1), verbs.FindAllString(ref, -1); !slices.Equal(got, want) {
				t.Errorf("%s: %s has verbs %q, English has %q: %q vs %q", lang, key, got, want, tmpl, ref)
			}
		}
	}
}

func TestEffortThinkingAndDefaultModelStrings(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	for lang, want := range map[string]string{
		"zh-CN": "当前目录暂无会话。",
		"zh-TW": "目前目錄暫無工作階段。",
		"en":    "No saved sessions in current directory.",
	} {
		if got := T(lang, "no_sessions"); got != want {
			t.Errorf("%s: no_sessions = %q, want %q", lang, got, want)
		}
	}

	effort := []string{"cmd_effort", "effort_title", "effort_switched"}
	thinking := []string{"cmd_thinking", "thinking_title", "thinking_switched_on", "thinking_switched_off"}
	for lang, terms := range map[string][2]string{
		"zh-CN": {"推理强度", "思考显示"},
		"zh-TW": {"推理強度", "思考顯示"},
		"en":    {"effort", "thinking"},
	} {
		direct := catalog[lang]
		for _, group := range []struct {
			keys        []string
			term, other string
		}{
			{effort, strings.ToLower(terms[0]), strings.ToLower(terms[1])},
			{thinking, strings.ToLower(terms[1]), strings.ToLower(terms[0])},
		} {
			for _, key := range group.keys {
				tmpl, ok := direct[key]
				if !ok || strings.TrimSpace(tmpl) == "" {
					t.Errorf("%s: %s missing from the direct catalog", lang, key)
					continue
				}
				if lower := strings.ToLower(tmpl); !strings.Contains(lower, group.term) || strings.Contains(lower, group.other) {
					t.Errorf("%s: %s must say %q and not %q: %q", lang, key, group.term, group.other, tmpl)
				}
			}
		}
		for _, key := range []string{"cmd_effort", "cmd_thinking", "effort_title", "thinking_title", "thinking_switched_on", "thinking_switched_off"} {
			tmpl, ok := direct[key]
			if !ok || strings.TrimSpace(tmpl) == "" {
				t.Errorf("%s: %s missing from the direct catalog", lang, key)
				continue
			}
			if strings.Contains(tmpl, "%") {
				t.Errorf("%s: %s must not contain format verbs: %q", lang, key, tmpl)
				continue
			}
			if got := T(lang, key); got != tmpl {
				t.Errorf("%s: T(%s) = %q, want the direct string %q", lang, key, got, tmpl)
			}
		}
		for _, key := range []string{"effort_switched", "models_saved_default"} {
			tmpl, ok := direct[key]
			if !ok || strings.TrimSpace(tmpl) == "" {
				t.Errorf("%s: %s missing from the direct catalog", lang, key)
				continue
			}
			if n := strings.Count(tmpl, "%"); n != 1 || !strings.Contains(tmpl, "%s") {
				t.Errorf("%s: %s must contain exactly one %%s verb: %q", lang, key, tmpl)
				continue
			}
			got := T(lang, key, "high")
			if !strings.Contains(got, "high") || strings.Contains(got, "%") {
				t.Errorf("%s: %s did not format cleanly: %q", lang, key, got)
			}
		}
		for _, pair := range [][2]string{
			{"cmd_effort", "cmd_thinking"},
			{"effort_title", "thinking_title"},
			{"effort_switched", "thinking_switched_on"},
			{"thinking_switched_on", "thinking_switched_off"},
			{"thinking_title", "thinking_switched_on"},
		} {
			if direct[pair[0]] == "" || direct[pair[0]] == direct[pair[1]] {
				t.Errorf("%s: %s and %s are identical or missing: %q / %q", lang, pair[0], pair[1], direct[pair[0]], direct[pair[1]])
			}
		}
	}

	if got := T("en", "models_saved_default", "demo-model"); got != "Saved default model: demo-model" {
		t.Errorf("en models_saved_default = %q", got)
	}
}

func TestModeDescriptionsNoDuplicatePrefixAndNewCommandKeys(t *testing.T) {
	locales := []string{"zh-CN", "zh-TW", "en"}
	for _, lang := range locales {
		direct := catalog[lang]
		autoDesc := direct["mode_auto_desc"]
		planDesc := direct["mode_plan_desc"]
		if strings.TrimSpace(autoDesc) == "" || strings.HasPrefix(strings.ToLower(autoDesc), "auto") {
			t.Errorf("%s: mode_auto_desc must be non-empty without repeating 'auto' prefix: %q", lang, autoDesc)
		}
		if strings.TrimSpace(planDesc) == "" || strings.HasPrefix(strings.ToLower(planDesc), "plan") {
			t.Errorf("%s: mode_plan_desc must be non-empty without repeating 'plan' prefix: %q", lang, planDesc)
		}
	}

	plainKeys := []string{
		"cmd_btw",
		"cmd_rename",
		"cmd_handoff",
		"cmd_timeline",
		"cmd_context",
		"cmd_usage",
		"cmd_add_dir",
		"cmd_boost",
		"cmd_review",
		"usage_title",
		"context_title",
		"timeline_title",
		"handoff_title",
		"agent_reset",
		"boost_enabled",
		"boost_disabled",
	}
	fmtKeys := []string{
		"rename_saved",
		"agent_switched",
		"add_dir_added",
	}

	for _, lang := range locales {
		direct := catalog[lang]
		for _, key := range plainKeys {
			tmpl, ok := direct[key]
			if !ok || strings.TrimSpace(tmpl) == "" {
				t.Errorf("%s: %s missing from direct catalog", lang, key)
				continue
			}
			if strings.Contains(tmpl, "%") {
				t.Errorf("%s: %s must not contain format verbs: %q", lang, key, tmpl)
			}
			if lang != "en" && tmpl == catalog["en"][key] {
				t.Errorf("%s: %s is identical to English: %q", lang, key, tmpl)
			}
			if got := T(lang, key); got != tmpl {
				t.Errorf("%s: T(%s) = %q, want %q", lang, key, got, tmpl)
			}
		}
		for _, key := range fmtKeys {
			tmpl, ok := direct[key]
			if !ok || strings.TrimSpace(tmpl) == "" {
				t.Errorf("%s: %s missing from direct catalog", lang, key)
				continue
			}
			if strings.Count(tmpl, "%") != 1 || !strings.Contains(tmpl, "%s") {
				t.Errorf("%s: %s must contain exactly one %%s verb: %q", lang, key, tmpl)
				continue
			}
			if lang != "en" && tmpl == catalog["en"][key] {
				t.Errorf("%s: %s is identical to English: %q", lang, key, tmpl)
			}
			got := T(lang, key, "sample-arg")
			if !strings.Contains(got, "sample-arg") || strings.Contains(got, "%") {
				t.Errorf("%s: %s did not format cleanly: %q", lang, key, got)
			}
		}
		if direct["boost_enabled"] == direct["boost_disabled"] {
			t.Errorf("%s: boost_enabled and boost_disabled are identical", lang)
		}
		if direct["agent_switched"] == direct["agent_reset"] {
			t.Errorf("%s: agent_switched and agent_reset are identical", lang)
		}
	}
}

// TestBedrockConnectStringsAreDirect: the region prompt and the optional
// AWS key prompt are translated in every language, carry no format verb,
// and name the environment rather than a secret to paste.
func TestBedrockConnectStringsAreDirect(t *testing.T) {
	for _, l := range AllLanguages() {
		direct := catalog[l.Code]
		for _, key := range []string{"connect_region", "connect_aws_env"} {
			tmpl, ok := direct[key]
			if !ok || strings.TrimSpace(tmpl) == "" {
				t.Errorf("%s: %s missing from the direct catalog", l.Code, key)
				continue
			}
			if strings.Contains(tmpl, "%") || strings.ContainsAny(tmpl, "{}") {
				t.Errorf("%s: %s must not contain format verbs: %q", l.Code, key, tmpl)
				continue
			}
			if l.Code != "en" && tmpl == catalog["en"][key] {
				t.Errorf("%s: %s is the English string: %q", l.Code, key, tmpl)
			}
			if got := T(l.Code, key); got != tmpl {
				t.Errorf("%s: T(%s) = %q, want the direct string %q", l.Code, key, got, tmpl)
			}
		}
		if lower := strings.ToLower(direct["connect_region"]); !strings.Contains(lower, "aws") {
			t.Errorf("%s: connect_region must name AWS: %q", l.Code, direct["connect_region"])
		}
		if lower := strings.ToLower(direct["connect_aws_env"]); !strings.Contains(lower, "bedrock") || !strings.Contains(lower, "aws") {
			t.Errorf("%s: connect_aws_env must name Bedrock and the AWS environment: %q", l.Code, direct["connect_aws_env"])
		}
	}
	if got := T("en", "connect_region"); got != "AWS Region (e.g. us-east-1)" {
		t.Errorf("en connect_region = %q", got)
	}
}
