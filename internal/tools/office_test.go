package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestOfficeRoundTrip(t *testing.T) {
	dir := t.TempDir()
	env := &Env{Workspace: dir}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, tc := range []struct{ ext, body, check, pdf string }{
		{"docx", `"title":"Report","sections":[{"heading":"Intro","paragraph":"A & B","bullets":["blue"],"table":[["Code","Color"],["7","cyan"]],"callout":"Note"}]`, "# Report;# Intro;A & B;- blue;| 7 | cyan |;Note", "cyan"},
		{"xlsx", `"sheets":[{"name":"Expenses","rows":[["ID","Qty","Unit","Total"],[true,3,7,"=B2*C2"],[false,1,10,"=B3*C3"],["a",2,5,"=B4*C4"],["Sum",null,null,"=SUM(D2:D4)"]]},{"name":"Stats","rows":[["=Expenses!D5"]]}]`, "Expenses;Stats;A2: true;=B2*C2;=SUM(D2:D4);=Expenses!D5", "41"},
		{"pptx", `"slides":[{"title":"Review","subtitle":"Progress","bullets":["Budget"],"table":[["Q1","Q2"],["alpha","beta"]],"notes":"Private"},{"title":"Questions"}]`, "Review;Progress;Budget;| alpha | beta |;Notes:;Private;Questions", "beta"},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			dir := t.TempDir()
			env := &Env{Workspace: dir}
			path := "book." + tc.ext
			raw := json.RawMessage(fmt.Sprintf(`{"path":%q,"format":%q,%s}`, path, tc.ext, tc.body))
			if _, err := new(OfficeCreateTool).Execute(ctx, raw, env); err != nil {
				t.Fatal(err)
			}
			read := func(args string) RichOutput {
				out, err := new(ReadFileTool).ExecuteRich(ctx, json.RawMessage(args), env)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			out := read(`{"path":"` + path + `"}`)
			for _, s := range strings.Split(tc.check, ";") {
				if !strings.Contains(out.Text, s) {
					t.Fatalf("missing %s: %s", s, out.Text)
				}
			}
			if tc.ext == "xlsx" {
				v := read(`{"path":"book.xlsx","sheet_index":1,"visible_cells":"A1:D2","content_layers":["data"]}`).Text
				if strings.Contains(v, "=") || strings.Contains(v, "A3:") || !strings.Contains(v, "A2: true") {
					t.Fatal(v)
				}
			}
			if tc.ext == "xlsx" && runtime.GOOS == "linux" {
				if bin, e := exec.LookPath("soffice"); e == nil {
					if real, e := filepath.EvalSymlinks(bin); e == nil {
						program := filepath.Dir(real)
						if _, e := os.Stat(filepath.Join(program, "libswlo.so")); e == nil {
							if _, e := os.Stat(filepath.Join(program, "libsclo.so")); os.IsNotExist(e) {
								t.Skip("LibreOffice installed without Calc")
							}
						}
					}
				}
			}
			for _, bin := range []string{"soffice", "pdftotext", "pdftoppm"} {
				if _, err := exec.LookPath(bin); err != nil {
					t.Skip(err)
				}
			}
			dst := t.TempDir()
			cmd := exec.CommandContext(ctx, "soffice", "-env:UserInstallation=file://"+filepath.ToSlash(filepath.Join(dst, "profile")), "--headless", "--convert-to", "pdf", "--outdir", dir, filepath.Join(dir, path))
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, b)
			} else {
				t.Logf("soffice: %s", b)
			}
			pdf := read(`{"path":"book.pdf","start_page":1,"end_page":1,"content_layers":["page_text","page_image"]}`)
			t.Logf("converted: %q", pdf.Text)
			if !strings.Contains("\n"+pdf.Text+"\n", "\n"+tc.pdf+"\n") || len(pdf.Images) != 1 || strings.Contains(pdf.Text, "Private") {
				t.Fatal("bad PDF")
			}
			if tc.ext == "xlsx" {
				if page := read(`{"path":"book.pdf","start_page":2,"end_page":2}`).Text; strings.TrimSpace(page) != "41" {
					t.Fatalf("wrong cross-sheet total %q", page)
				}
			}
			if dst := os.Getenv("LYON_TEST_CAPTURE"); dst != "" {
				image, err := base64.StdEncoding.DecodeString(pdf.Images[0].Base64Data)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dst, tc.ext+".png"), image, 0600); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	if _, err := new(OfficeCreateTool).Execute(ctx, []byte(`{"format":"docx","path":"../escape.docx"}`), env); err == nil {
		t.Fatal("escaped")
	}
}

func BenchmarkOfficeCreate(b *testing.B) {
	env := &Env{Workspace: b.TempDir()}
	for ext, body := range map[string]string{"docx": `"sections":[{"heading":"Report","paragraph":"A & B","bullets":["review"]}]`, "xlsx": `"sheets":[{"name":"Expenses","rows":[["Total",2,5,"=B1*C1"]]}]`, "pptx": `"slides":[{"title":"Report","bullets":["review"],"notes":"Reminder"}]`} {
		b.Run(ext, func(b *testing.B) {
			raw := json.RawMessage(fmt.Sprintf(`{"path":"test.%s","format":%q,%s}`, ext, ext, body))
			var req officeRequest
			if err := decodeArgs(raw, &req); err != nil {
				b.Fatal(err)
			}
			b.Run("package", func(b *testing.B) {
				for b.Loop() {
					if _, err := req.build(); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("synced", func(b *testing.B) {
				tool := new(OfficeCreateTool)
				for b.Loop() {
					if _, err := tool.Execute(b.Context(), raw, env); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
