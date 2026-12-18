package tools

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedSiteLinks(t *testing.T) {
	base, _ := url.Parse("https://example.org/")
	got := parseSiteLinks(base, `<a href="//elsewhere.org/">release</a><a href="/v2">Release 2</a><a href="/x">unrelated</a>`, []string{"release"}, 5)
	if len(got) != 1 || got[0].URL != "https://example.org/v2" {
		t.Fatal(got)
	}
}
func TestDeclarationBeforeReferences(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lib.go"), []byte("Beta()\nBetamax()\nfunc Beta() {}"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := (&GrepSearchTool{}).Execute(context.Background(), []byte(`{"query":"Beta","symbol":true}`), &Env{Workspace: dir})
	if err != nil || strings.Contains(got, "Betamax") || !strings.Contains(got, "func Beta") || !strings.Contains(got, "lib.go:1:") || strings.Index(got, "func Beta") > strings.Index(got, "lib.go:1:") {
		t.Fatal(got, err)
	}
}
