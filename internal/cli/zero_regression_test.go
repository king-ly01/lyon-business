package cli

import (
	"bytes"
	"testing"

	"github.com/king-ly01/lyon-business/internal/agent"
	"github.com/king-ly01/lyon-business/internal/i18n"
	"github.com/king-ly01/lyon-business/internal/model"
)

func TestZeroRegression(t *testing.T) {
	t.Run("B17/host-version", TestSharingAttachHostVersionWarning)
	t.Run("B30/language", func(t *testing.T) {
		setupEnv(t, "en")
		var out, warnings bytes.Buffer
		client := &model.Client{Lang: "en"}
		a := &app{lang: "en", engine: &agent.Engine{Lang: "en", Client: client}, stdout: &out, stderr: &warnings}
		for _, next := range []string{"zh-CN", "en"} {
			prev := a.lang
			out.Reset()
			if a.handleSlashCommand("/language " + next) {
				t.Fatal("language switch exited")
			}
			want := i18n.T(prev, "lang_switched", next, i18n.Lookup(next).NativeName) + "\n"
			if out.String() != want || warnings.Len() != 0 {
				t.Fatalf("got %q, warnings %q, want %q", out.String(), warnings.String(), want)
			}
			if a.lang != next || a.engine.Lang != next || client.Lang != next {
				t.Fatal("new locale not propagated")
			}
		}
	})
}
