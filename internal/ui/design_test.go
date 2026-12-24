package ui

import (
	"strings"
	"testing"
)

func TestDesign(t *testing.T) {
	for _, w := range []int{20, 24, 40, 56, 75, 76, 96, 120, 160, 240} {
		for _, theme := range []string{"edge", "sigil"} {
			b := RenderBanner(BannerInfo{Width: w, Theme: theme, Configured: true, Workspace: strings.Repeat("中文", 50)}, false)
			if w == 40 || w == 76 {
				t.Log("\n" + b)
			}
			h, n := 1, w
			if w >= 40 {
				h, n = 4, 40
			}
			if w >= 76 {
				// A wide banner spans the grid minus a margin column each side.
				h, n = 10, w-2
				if theme == "sigil" {
					h = 9
				}
			}
			if strings.Count(b, "\n") != h {
				t.Fatal(b)
			}
			for _, l := range strings.Split(strings.TrimSuffix(b, "\n"), "\n") {
				if cells(l) > n || w >= 40 && cells(l) != n {
					t.Fatalf("%d: %q", cells(l), l)
				}
			}
		}
	}
	s := "# 中文列已对齐\n## 宽度计算\n```rust\nfn cells() { // 中文\n  let x = 42;\n}\n```\n## 回归测试\n| 样本 | 字节数 | 显示列 | 结果 |\n|---|---:|---:|---|\n| Lyon | 4 | 4 | ✓ 通过 |\n| 中文 | 6 | 4 | ✓ 通过 |\n### 验收步骤\n> [!TIP]\n> 使用 /density compact"
	var a, b markdown
	full := a.push(s, true, 75, "rich", false)
	t.Log("\n" + full)
	var pieces strings.Builder
	for _, r := range s {
		pieces.WriteString(b.push(string(r), false, 75, "rich", false))
	}
	pieces.WriteString(b.push("", true, 75, "rich", false))
	if full != pieces.String() {
		t.Fatal(pieces.String())
	}
	want := `  中文列已对齐
  宽度计算
─── rust ───
fn cells() { // 中文
  let x = 42;
}
──────────────
  回归测试
样本  字节数  显示列  结果
────────────────────────────
Lyon       4       4  ✓ 通过
中文       6       4  ✓ 通过
  验收步骤
  TIP
  使用 /density compact`
	if full != want {
		t.Fatalf("got %q, want %q", full, want)
	}
}
