package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/config"
)

// TestSetLanguageConfirmsInPreviousLanguageAndPersists: en -> zh-CN prints the
// English restart notice, the language the user was reading, while the app and
// the persisted file move to zh-CN. zh-CN -> ja then prints the Chinese notice.
func TestSetLanguageConfirmsInPreviousLanguageAndPersists(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	var out, errOut bytes.Buffer
	a := &app{stdout: &out, stderr: &errOut, lang: "en", engine: &agent.Engine{}}
	a.setLanguage("zh-CN")

	want := "Language switched to: zh-CN (简体中文). Restart Lyon Business to apply to the full UI."
	if got := out.String(); !strings.Contains(got, want) || strings.Contains(got, "界面语言已切换") {
		t.Errorf("setLanguage output = %q, want the English notice %q", got, want)
	}
	if a.lang != "zh-CN" || a.engine.Lang != "zh-CN" {
		t.Errorf("app language = %q, engine = %q; want zh-CN", a.lang, a.engine.Lang)
	}
	if got := config.LoadLanguage(); got != "zh-CN" {
		t.Errorf("persisted language = %q, want zh-CN", got)
	}
	if errOut.Len() != 0 {
		t.Errorf("unexpected stderr: %q", errOut.String())
	}

	out.Reset()
	a.setLanguage("ja")
	if got := out.String(); !strings.Contains(got, "界面语言已切换为: ja (日本語)。重启 Lyon Business 后全部界面生效。") {
		t.Errorf("setLanguage output = %q, want the Simplified Chinese notice", got)
	}
	if a.lang != "ja" || config.LoadLanguage() != "ja" {
		t.Errorf("language after the second switch = %q / %q, want ja", a.lang, config.LoadLanguage())
	}
}
