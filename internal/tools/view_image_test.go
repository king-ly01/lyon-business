package tools

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

func TestViewImage(t *testing.T) {
	env, ws := imageTestEnv(t)
	tool, _ := NewDefaultRegistry().Get("view_image")
	if tool.Capability() != permissions.CapRead || !json.Valid(tool.Parameters()) {
		t.Fatal("bad registration")
	}
	view := func(args string) (RichOutput, error) {
		return tool.(RichTool).ExecuteRich(context.Background(), json.RawMessage(args), env)
	}
	save := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ws, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	data := encodeTestImage(t, ".png")
	save("frame.png", data)
	out, err := view(`{"path":"frame.png","crop":{"x":1,"y":2,"width":4,"height":3},"scale":2}`)
	if err != nil || len(out.Images) != 1 || !NonblankImage(out.Images[0]) {
		t.Fatalf("view: %v %s", err, out.Text)
	}
	src, err := decodeBoundedImage(out.Images[0])
	if err != nil || src.Bounds() != image.Rect(0, 0, 8, 6) {
		t.Fatal("wrong dimensions", err)
	}
	if r, g, _, _ := src.At(0, 0).RGBA(); r>>8 != 32 || g>>8 != 64 {
		t.Fatal("wrong crop")
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	save("blank.png", buf.Bytes())
	out, err = view(`{"path":"blank.png","background":"#ff0000","max_width":4}`)
	if err != nil || NonblankImage(out.Images[0]) {
		t.Fatal("blank", err)
	}
	src, err = decodeBoundedImage(out.Images[0])
	if err != nil || src.Bounds().Dx() != 4 || color.RGBAModel.Convert(src.At(0, 0)) != (color.RGBA{R: 255, A: 255}) {
		t.Fatal("background or size", err)
	}
	binary.BigEndian.PutUint32(data[16:], 1<<23)
	binary.BigEndian.PutUint32(data[29:], crc32.ChecksumIEEE(data[12:29]))
	save("huge.png", data)
	if _, err = view(`{"path":"huge.png"}`); err == nil || !strings.Contains(err.Error(), "pixel limit") {
		t.Fatalf("decode guard: %v", err)
	}
	if err := os.Symlink(filepath.Join(ws, "frame.png"), filepath.Join(ws, "link.png")); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{`{"path":"../frame.png"}`, `{"path":"link.png"}`, `{"path":"frame.png","crop":{"x":7,"width":2,"height":1}}`, `{"path":"frame.png","scale":0}`, `{"path":"frame.png","background":"nope"}`, `{"path":"notes.txt"}`} {
		if out, err := view(args); err == nil || len(out.Images) > 0 {
			t.Fatalf("accepted %s", args)
		}
	}
}
