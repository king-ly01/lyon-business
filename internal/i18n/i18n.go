package i18n

import (
	_ "embed"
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

//go:embed catalog.tsv
var translations string

// Empty or omitted cells inherit the fallback chain in T.
var catalog = func() map[string]map[string]string {
	header, rows, _ := strings.Cut(translations, "\n")
	codes := strings.Split(strings.TrimSuffix(header, "\r"), "\t")[1:]
	out := make(map[string]map[string]string, len(codes))
	for _, code := range codes {
		out[code] = make(map[string]string)
	}
	for row := range strings.Lines(rows) {
		key, cells, _ := strings.Cut(strings.TrimRight(row, "\r\n"), "\t")
		for _, code := range codes {
			if cells == "" {
				break
			}
			var text string
			text, cells, _ = strings.Cut(cells, "\t")
			if text != "" {
				out[code][key] = text
			}
		}
	}
	return out
}()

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
