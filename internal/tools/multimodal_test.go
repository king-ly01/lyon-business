package tools

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOfficeExternalParts(t *testing.T) {
	env := &Env{Workspace: t.TempDir()}
	create := func(name string, parts map[string]string) {
		t.Helper()
		f, err := os.Create(filepath.Join(env.Workspace, name))
		if err != nil {
			t.Fatal(err)
		}
		z := zip.NewWriter(f)
		for part, text := range parts {
			w, err := z.Create(part)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(text)); err != nil {
				t.Fatal(err)
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	create("sample.xlsx", map[string]string{
		"xl/workbook.xml":            `<workbook xmlns:r="rels"><sheets><sheet r:id="rId5" name="Costs"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="rId5" Target="/xl/worksheets/sheet7.xml"/></Relationships>`,
		"xl/sharedStrings.xml":       `<sst><si><r><t>Rich</t></r><r><t> text</t></r></si></sst>`,
		"xl/worksheets/sheet7.xml":   `<worksheet><sheetData><row><c r="A1" t="s"><v>0</v></c><c r="B1"><f>1+2</f><v>3</v></c></row></sheetData></worksheet>`,
	})
	read := func(raw string) string {
		out, err := new(ReadFileTool).ExecuteRich(context.Background(), []byte(raw), env)
		if err != nil {
			t.Fatal(err)
		}
		return out.Text
	}
	if s := read(`{"path":"sample.xlsx","content_layers":["data","formulas"]}`); !strings.Contains(s, "A1: Rich text") || !strings.Contains(s, "B1: 3  =1+2") {
		t.Fatal(s)
	}
	for _, ext := range []string{"odt", "ods", "odp"} {
		create("sample."+ext, map[string]string{"content.xml": `<office:text><text:h>Heading</text:h><text:p>Content</text:p></office:text>`})
		if s := read(`{"path":"sample.` + ext + `"}`); s != "# Heading\nContent" {
			t.Fatal(s)
		}
	}
	if s := pdfLiterals([]byte("stream BT (hello) Tj ET endstream stream BT (world) Tj ET endstream"), 2, 2); s != "world" {
		t.Fatal(s)
	}
}
func TestVideoFrame(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(err)
		}
	}
	env := &Env{Workspace: t.TempDir()}
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=blue:s=160x90:d=1", "-c:v", "mpeg4", filepath.Join(env.Workspace, "clip.mp4"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	out, err := new(ReadFileTool).ExecuteRich(t.Context(), []byte(`{"path":"clip.mp4","frame_seconds":0.2}`), env)
	if err != nil || !strings.Contains(out.Text, "video") || len(out.Images) != 1 {
		t.Fatalf("%v: %s", err, out.Text)
	}
	data, err := base64.StdEncoding.DecodeString(out.Images[0].Base64Data)
	if err != nil || imageSize(data) == "" {
		t.Fatal("bad frame")
	}
}
