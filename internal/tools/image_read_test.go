package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func imageTestEnv(t *testing.T) (*Env, string) {
	t.Helper()
	ws := t.TempDir()
	return &Env{Workspace: ws}, ws
}

func encodeTestImage(t *testing.T, ext string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 32), G: uint8(y * 32), B: 0x7f, A: 0xff})
		}
	}
	var buf bytes.Buffer
	var err error
	switch ext {
	case ".png":
		err = png.Encode(&buf, img)
	case ".jpg", ".jpeg":
		err = jpeg.Encode(&buf, img, nil)
	case ".gif":
		err = gif.Encode(&buf, img, nil)
	default:
		t.Fatalf("encodeTestImage: unsupported extension %q", ext)
	}
	if err != nil {
		t.Fatalf("encode %s fixture: %v", ext, err)
	}
	return buf.Bytes()
}

func riffTestBytes(form string, body []byte) []byte {
	out := make([]byte, 0, 8+len(body))
	out = append(out, "RIFF"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(4+len(body)))
	return append(append(out, form...), body...)
}

func imageArgs(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return b
}

func TestReadFileImageAccepted(t *testing.T) {
	ctx := context.Background()
	env, ws := imageTestEnv(t)
	tool := &ReadFileTool{}

	pngBytes := encodeTestImage(t, ".png")
	jpegBytes := encodeTestImage(t, ".jpg")
	gifBytes := encodeTestImage(t, ".gif")
	// A real 8x8 lossless WebP (VP8L chunk) written by Pillow; Pillow and ffmpeg both decode it.
	realWebP, err := base64.StdEncoding.DecodeString("UklGRi4AAABXRUJQVlA4TCIAAAAvB8ABALkyRPQ/dhHR/wBhtlFRzp9zryMYkPmLCaB6oP8A")
	if err != nil {
		t.Fatalf("decode WebP fixture: %v", err)
	}

	cases := []struct {
		name      string
		file      string
		data      []byte
		mime      string
		lineRange bool
	}{
		{"png", "a.png", pngBytes, "image/png", true},
		{"png nested path", "nested/shot.png", pngBytes, "image/png", false},
		{"png uppercase extension", "a.PNG", pngBytes, "image/png", false},
		{"jpg", "a.jpg", jpegBytes, "image/jpeg", false},
		{"jpg uppercase extension", "a.JPG", jpegBytes, "image/jpeg", false},
		{"jpeg", "a.jpeg", jpegBytes, "image/jpeg", false},
		{"jpeg uppercase extension", "a.JPEG", jpegBytes, "image/jpeg", false},
		{"gif", "a.gif", gifBytes, "image/gif", false},
		{"gif uppercase extension", "a.GIF", gifBytes, "image/gif", false},
		{"webp uppercase extension", "a.WebP", realWebP, "image/webp", false},
		{"webp bare header", "a.webp", riffTestBytes("WEBP", nil), "image/webp", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fullPath := filepath.Join(ws, tc.file)
			if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
				t.Fatalf("mkdir fixture parent: %v", err)
			}
			if err := os.WriteFile(fullPath, tc.data, 0o644); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			args := map[string]any{"path": tc.file}
			if tc.lineRange {
				args["start_line"] = 2
				args["end_line"] = 3
			}
			raw := imageArgs(t, args)

			rich, err := tool.ExecuteRich(ctx, raw, env)
			if err != nil {
				t.Fatalf("ExecuteRich: %v", err)
			}
			if len(rich.Images) != 1 {
				t.Fatalf("got %d images, want 1 (text %q)", len(rich.Images), rich.Text)
			}
			img := rich.Images[0]
			if img.MIMEType != tc.mime {
				t.Errorf("MIMEType = %q, want %q", img.MIMEType, tc.mime)
			}
			decoded, err := base64.StdEncoding.DecodeString(img.Base64Data)
			if err != nil {
				t.Fatalf("decode base64: %v", err)
			}
			if !bytes.Equal(decoded, tc.data) {
				t.Errorf("decoded image differs from fixture (%d vs %d bytes)", len(decoded), len(tc.data))
			}
			dims := ", 8x8"
			if len(tc.data) < 30 {
				dims = ""
			}
			wantText := fmt.Sprintf("[image: %s (%s, %d bytes%s)]", tc.file, tc.mime, len(tc.data), dims)
			if rich.Text != wantText {
				t.Errorf("ExecuteRich text = %q, want %q", rich.Text, wantText)
			}

			got, err := tool.Execute(ctx, raw, env)
			if err != nil || got != wantText {
				t.Errorf("Execute = (%q, %v), want (%q, nil)", got, err, wantText)
			}
		})
	}
}

func TestReadFileImageSizeLimit(t *testing.T) {
	ctx := context.Background()
	env, ws := imageTestEnv(t)
	tool := &ReadFileTool{}

	exact := make([]byte, maxImageBytes)
	copy(exact, encodeTestImage(t, ".png"))
	if err := os.WriteFile(filepath.Join(ws, "exact.png"), exact, 0o644); err != nil {
		t.Fatalf("write exact.png: %v", err)
	}

	rich, err := tool.ExecuteRich(ctx, imageArgs(t, map[string]any{"path": "exact.png"}), env)
	if err != nil {
		t.Fatalf("ExecuteRich exact.png: %v", err)
	}
	if rich.Text != "[image: exact.png (image/png, 4194304 bytes, 8x8)]" {
		t.Errorf("text = %q", rich.Text)
	}
	if len(rich.Images) != 1 {
		t.Fatalf("got %d images, want 1", len(rich.Images))
	}
	decoded, err := base64.StdEncoding.DecodeString(rich.Images[0].Base64Data)
	if err != nil {
		t.Fatalf("decode base64: %v", err)
	}
	if len(decoded) != 4194304 || !bytes.Equal(decoded, exact) {
		t.Errorf("decoded %d bytes, want the 4194304-byte fixture", len(decoded))
	}

	over := make([]byte, maxImageBytes+1)
	copy(over, exact)
	if err := os.WriteFile(filepath.Join(ws, "over.png"), over, 0o644); err != nil {
		t.Fatalf("write over.png: %v", err)
	}
	rich, err = tool.ExecuteRich(ctx, imageArgs(t, map[string]any{"path": "over.png"}), env)
	if err == nil || err.Error() != "over.png: image is 4194305 bytes, exceeding the 4 MiB limit" {
		t.Fatalf("ExecuteRich over.png error = %v, want the stat-size rejection", err)
	}
	if rich.Images != nil {
		t.Errorf("Images = %v, want nil on error", rich.Images)
	}
}

func TestReadFileImageRejected(t *testing.T) {
	ctx := context.Background()
	env, ws := imageTestEnv(t)
	tool := &ReadFileTool{}

	pngBytes := encodeTestImage(t, ".png")
	jpegBytes := encodeTestImage(t, ".jpg")
	gifBytes := encodeTestImage(t, ".gif")
	webpBytes, err := base64.StdEncoding.DecodeString("UklGRi4AAABXRUJQVlA4TCIAAAAvB8ABALkyRPQ/dhHR/wBhtlFRzp9zryMYkPmLCaB6oP8A")
	if err != nil {
		t.Fatalf("decode WebP fixture: %v", err)
	}

	cases := []struct {
		name    string
		file    string
		data    []byte
		wantErr string
	}{
		{"empty png", "empty.png", nil, "0 bytes"},
		{"empty webp", "empty.webp", nil, "0 bytes"},
		{"text as png", "text.png", []byte("hello world, not an image"), "image/png"},
		{"nul bytes as jpg", "nul.jpg", bytes.Repeat([]byte{0}, 64), "image/jpeg"},
		{"truncated png header", "trunc.png", []byte("\x89PNG\r\n"), "image/png"},
		{"truncated jpeg header", "trunc.jpg", []byte{0xff, 0xd8}, "image/jpeg"},
		{"truncated gif header", "trunc.gif", []byte("GIF89"), "image/gif"},
		{"truncated webp header", "trunc.webp", []byte("RIFF\x00\x00\x00\x00WEB"), "image/webp"},
		{"png bytes as jpg", "mislabelled.jpg", pngBytes, "image/jpeg"},
		{"jpeg bytes as png", "mislabelled.png", jpegBytes, "image/png"},
		{"gif bytes as jpeg", "mislabelled.jpeg", gifBytes, "image/jpeg"},
		{"webp bytes as png", "mislabelled-webp.png", webpBytes, "image/png"},
		{"riff wave as webp", "wave.webp", riffTestBytes("WAVE", make([]byte, 16)), "image/webp"},
		{"text riff as webp", "text.webp", []byte("RIFFaaaaWEBPhello world"), "image/webp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(ws, tc.file), tc.data, 0o644); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			raw := imageArgs(t, map[string]any{"path": tc.file})

			rich, err := tool.ExecuteRich(ctx, raw, env)
			if err == nil {
				t.Fatalf("ExecuteRich succeeded with %q, want error", rich.Text)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
			}
			if rich.Images != nil {
				t.Errorf("Images = %v, want nil on error", rich.Images)
			}
			if out, err := tool.Execute(ctx, raw, env); err == nil {
				t.Errorf("Execute succeeded with %q, want error", out)
			}
		})
	}
}

func TestReadFileImageSecurity(t *testing.T) {
	ctx := context.Background()
	tool := &ReadFileTool{}
	secret := encodeTestImage(t, ".png")

	root := t.TempDir()
	ws := filepath.Join(root, "sub")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.png"), secret, 0o644); err != nil {
		t.Fatalf("write parent secret: %v", err)
	}
	env := &Env{Workspace: ws}

	outsideSecret := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(outsideSecret, secret, 0o644); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(ws, "escape.png")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(filepath.Dir(outsideSecret), filepath.Join(ws, "escape-dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "dir.png"), 0o755); err != nil {
		t.Fatalf("mkdir dir.png: %v", err)
	}

	cases := []struct {
		name    string
		path    string
		env     *Env
		wantErr string
	}{
		{"parent directory escape", "../secret.png", env, ""},
		{"file symlink", "escape.png", env, ""},
		{"directory symlink", "escape-dir/secret.png", env, ""},
		{"directory with image extension", "dir.png", env, "is a directory"},
		{"nil env", "dir.png", nil, ""},
		{"empty workspace", "dir.png", &Env{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := imageArgs(t, map[string]any{"path": tc.path})
			rich, err := tool.ExecuteRich(ctx, raw, tc.env)
			if err == nil {
				t.Fatalf("ExecuteRich succeeded with %q, want error", rich.Text)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
			}
			if rich.Images != nil {
				t.Errorf("Images = %v, want nil on error", rich.Images)
			}
			if out, err := tool.Execute(ctx, raw, tc.env); err == nil {
				t.Errorf("Execute succeeded with %q, want error", out)
			}
		})
	}
}

func TestReadFileImageTextUnchanged(t *testing.T) {
	ctx := context.Background()
	env, ws := imageTestEnv(t)
	tool := &ReadFileTool{}

	if err := os.WriteFile(filepath.Join(ws, "notes.txt"), []byte("alpha\nbeta\ngamma\ndelta\nepsilon\n"), 0o644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "data.bin"), encodeTestImage(t, ".png"), 0o644); err != nil {
		t.Fatalf("write data.bin: %v", err)
	}

	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"full file", map[string]any{"path": "notes.txt"}, "1: alpha\n2: beta\n3: gamma\n4: delta\n5: epsilon\n"},
		{"line range", map[string]any{"path": "notes.txt", "start_line": 2, "end_line": 4}, "2: beta\n3: gamma\n4: delta\n"},
		{"start beyond end", map[string]any{"path": "notes.txt", "start_line": 50}, "(empty or out of range)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := imageArgs(t, tc.args)
			got, err := tool.Execute(ctx, raw, env)
			if err != nil || got != tc.want {
				t.Fatalf("Execute = (%q, %v), want (%q, nil)", got, err, tc.want)
			}
			rich, err := tool.ExecuteRich(ctx, raw, env)
			if err != nil {
				t.Fatalf("ExecuteRich: %v", err)
			}
			if rich.Text != got {
				t.Errorf("ExecuteRich.Text = %q, want Execute's %q", rich.Text, got)
			}
			if rich.Images != nil {
				t.Errorf("Images = %v, want nil for a text file", rich.Images)
			}
		})
	}

	raw := imageArgs(t, map[string]any{"path": "data.bin"})
	got, err := tool.Execute(ctx, raw, env)
	if err != nil {
		t.Fatalf("Execute data.bin: %v", err)
	}
	rich, err := tool.ExecuteRich(ctx, raw, env)
	if err != nil {
		t.Fatalf("ExecuteRich data.bin: %v", err)
	}
	if rich.Text != got || rich.Images != nil {
		t.Errorf("data.bin via text path = (%q, %v), want (%q, nil)", rich.Text, rich.Images, got)
	}

	registered, ok := NewDefaultRegistry().Get("read_file")
	if !ok {
		t.Fatal("read_file is not registered")
	}
	if _, ok := registered.(RichTool); !ok {
		t.Errorf("registered read_file (%T) does not implement RichTool", registered)
	}
	desc := registered.Description()
	for _, want := range []string{".png", ".jpg", ".jpeg", ".webp", ".gif", "4 MiB", "multimodal"} {
		if !strings.Contains(desc, want) {
			t.Errorf("Description() = %q, want mention of %q", desc, want)
		}
	}
}

// Images inside the global skill directories follow the same allowlist as text:
// readable by absolute or "~/" path, never through a symlink or from a hidden
// entry, and never from elsewhere under HOME.
func TestReadFileImageFromGlobalSkillDir(t *testing.T) {
	ctx := context.Background()
	env, _ := newTestEnv(t) // isolates HOME and XDG_CONFIG_HOME
	tool := &ReadFileTool{}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	pngBytes := encodeTestImage(t, ".png")
	writePNG := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, pngBytes, 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		return path
	}
	symlink := func(link, target string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(link), err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s: %v", link, err)
		}
	}

	t.Setenv("LYON_EXTERNAL_SKILLS", "1")
	allowed := writePNG(filepath.Join(home, ".claude", "skills", "design", "assets", "shot.png"))
	for _, path := range []string{allowed, "~/.claude/skills/design/assets/shot.png"} {
		rich, err := tool.ExecuteRich(ctx, imageArgs(t, map[string]any{"path": path}), env)
		if err != nil {
			t.Fatalf("ExecuteRich %s: %v", path, err)
		}
		want := fmt.Sprintf("[image: %s (image/png, %d bytes, 8x8)]", path, len(pngBytes))
		if rich.Text != want || len(rich.Images) != 1 || rich.Images[0].MIMEType != "image/png" {
			t.Errorf("ExecuteRich %s = (%q, %d images), want (%q, 1 image)", path, rich.Text, len(rich.Images), want)
		}
	}

	outside := writePNG(filepath.Join(t.TempDir(), "secret.png"))
	hidden := writePNG(filepath.Join(home, ".codex", "skills", ".system", "hidden.png"))
	sshPNG := writePNG(filepath.Join(home, ".ssh", "id_png.png"))
	symlink(filepath.Join(home, ".claude", "skills", "design", "leak.png"), outside)
	symlink(filepath.Join(home, ".claude", "skills", "escape"), filepath.Dir(outside))
	for _, path := range []string{
		sshPNG,
		"~/.ssh/id_png.png",
		hidden,
		"~/.codex/skills/.system/hidden.png",
		filepath.Join(home, ".claude", "skills", "design", "leak.png"),
		filepath.Join(home, ".claude", "skills", "escape", "secret.png"),
	} {
		rich, err := tool.ExecuteRich(ctx, imageArgs(t, map[string]any{"path": path}), env)
		if err == nil || rich.Images != nil {
			t.Errorf("ExecuteRich %s = (%q, %v, %d images), want an error and no image", path, rich.Text, err, len(rich.Images))
		}
	}
}
