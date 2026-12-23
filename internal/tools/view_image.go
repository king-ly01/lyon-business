package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"math"
	"path/filepath"
	"strings"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

const maxImagePixels = 16 << 20

type ViewImageTool struct{}

func (*ViewImageTool) Name() string                       { return "view_image" }
func (*ViewImageTool) Capability() permissions.Capability { return permissions.CapRead }
func (*ViewImageTool) Description() string {
	return "Inspect a local screenshot or image (4 MiB, 16 MP). Optionally crop in source pixels, scale and composite on a background. PNG, JPEG, first GIF frame; WebP is pass-through only."
}
func (*ViewImageTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path"],"properties":{
		"path":{"type":"string"},
		"crop":{"type":"object","properties":{"x":{"type":"integer","minimum":0},"y":{"type":"integer","minimum":0},"width":{"type":"integer","minimum":1},"height":{"type":"integer","minimum":1}},"required":["width","height"]},
		"scale":{"type":"number","exclusiveMinimum":0,"maximum":16,"description":"Nearest-neighbor zoom factor"},
		"max_width":{"type":"integer","minimum":1},"max_height":{"type":"integer","minimum":1},
		"background":{"type":"string","description":"transparent (default), black, white or #RRGGBB"}
	}}`)
}
func (t *ViewImageTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	out, err := t.ExecuteRich(ctx, raw, env)
	return out.Text, err
}

func decodeBoundedImage(img ImageAttachment) (image.Image, error) {
	if len(img.Base64Data) > base64.StdEncoding.EncodedLen(maxImageBytes) {
		return nil, errors.New("image too large")
	}
	data, err := base64.StdEncoding.DecodeString(img.Base64Data)
	if err != nil || len(data) > maxImageBytes {
		return nil, errors.New("invalid image attachment")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxImagePixels/cfg.Height {
		return nil, fmt.Errorf("image %dx%d exceeds pixel limit", cfg.Width, cfg.Height)
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	return src, err
}

func (*ViewImageTool) ExecuteRich(ctx context.Context, raw json.RawMessage, env *Env) (RichOutput, error) {
	var in struct {
		Path, Background string
		Crop             *struct{ X, Y, Width, Height int }
		Scale            *float64
		MaxWidth         *int `json:"max_width"`
		MaxHeight        *int `json:"max_height"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return RichOutput{}, err
	}
	if _, ok := imageKinds[strings.ToLower(filepath.Ext(in.Path))]; !ok {
		return RichOutput{}, errors.New("expected a supported image path")
	}
	out, err := (&ReadFileTool{}).ExecuteRich(ctx, raw, env)
	if err != nil {
		return RichOutput{}, err
	}
	if len(out.Images) != 1 {
		return RichOutput{}, errors.New("expected one image")
	}
	transform := in.Crop != nil || in.Scale != nil || in.MaxWidth != nil || in.MaxHeight != nil || in.Background != ""
	if out.Images[0].MIMEType == "image/webp" {
		if transform {
			return RichOutput{}, errors.New("WebP transforms unavailable; use PNG")
		}
		return out, nil
	}
	src, err := decodeBoundedImage(out.Images[0])
	if err != nil {
		return RichOutput{}, err
	}
	r := src.Bounds()
	if !transform {
		out.Text += fmt.Sprintf(" %dx%d", r.Dx(), r.Dy())
		return out, nil
	}
	if c := in.Crop; c != nil {
		if c.X < 0 || c.Y < 0 || c.Width < 1 || c.Height < 1 || c.X > r.Dx()-c.Width || c.Y > r.Dy()-c.Height {
			return RichOutput{}, errors.New("crop outside image bounds")
		}
		r = image.Rect(c.X, c.Y, c.X+c.Width, c.Y+c.Height).Add(r.Min)
	}
	scale := 1.0
	if in.Scale != nil {
		scale = *in.Scale
	}
	if scale <= 0 || scale > 16 || in.MaxWidth != nil && *in.MaxWidth <= 0 || in.MaxHeight != nil && *in.MaxHeight <= 0 {
		return RichOutput{}, errors.New("invalid image scale or dimensions")
	}
	if in.MaxWidth != nil {
		scale = min(scale, float64(*in.MaxWidth)/float64(r.Dx()))
	}
	if in.MaxHeight != nil {
		scale = min(scale, float64(*in.MaxHeight)/float64(r.Dy()))
	}
	w, h := max(1, int(math.Round(float64(r.Dx())*scale))), max(1, int(math.Round(float64(r.Dy())*scale)))
	if w > maxImagePixels/h {
		return RichOutput{}, errors.New("scaled image exceeds pixel limit")
	}
	var bg color.Color
	switch s := strings.ToLower(strings.TrimSpace(in.Background)); s {
	case "", "transparent":
	case "white":
		bg = color.White
	case "black":
		bg = color.Black
	default:
		b, err := hex.DecodeString(strings.TrimPrefix(s, "#"))
		if err != nil || len(b) != 3 {
			return RichOutput{}, errors.New("expected #RRGGBB background")
		}
		bg = color.RGBA{b[0], b[1], b[2], 255}
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return RichOutput{}, err
		}
		for x := 0; x < w; x++ {
			dst.Set(x, y, src.At(r.Min.X+int(int64(x)*int64(r.Dx())/int64(w)), r.Min.Y+int(int64(y)*int64(r.Dy())/int64(h))))
		}
	}
	if bg != nil {
		back := image.NewRGBA(dst.Bounds())
		draw.Draw(back, back.Bounds(), image.NewUniform(bg), image.Point{}, draw.Src)
		draw.Draw(back, back.Bounds(), dst, image.Point{}, draw.Over)
		dst = back
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return RichOutput{}, err
	}
	if buf.Len() > maxImageBytes {
		return RichOutput{}, errors.New("PNG exceeds 4 MiB; reduce scale")
	}
	out.Images[0] = ImageAttachment{MIMEType: "image/png", Base64Data: base64.StdEncoding.EncodeToString(buf.Bytes())}
	out.Text += fmt.Sprintf(" crop=%v -> %dx%d PNG", r, w, h)
	return out, nil
}

// NonblankImage rejects undecodable, transparent and nearly flat frames. This
// is a negative filter only; it says nothing about where the frame came from.
func NonblankImage(img ImageAttachment) bool {
	src, err := decodeBoundedImage(img)
	if err != nil {
		return false
	}
	b := src.Bounds()
	if b.Dx() < 2 || b.Dy() < 2 {
		return false
	}
	var sum, sq [4]float64
	var n float64
	for y := b.Min.Y; y < b.Max.Y; y += 1 + b.Dy()/256 {
		for x := b.Min.X; x < b.Max.X; x += 1 + b.Dx()/256 {
			r, g, blue, a := src.At(x, y).RGBA()
			for i, v := range [4]uint32{r, g, blue, a} {
				f := float64(v >> 8)
				sum[i] += f
				sq[i] += f * f
			}
			n++
		}
	}
	for i := range sum {
		if sq[i]/n-math.Pow(sum[i]/n, 2) > 16 {
			return true
		}
	}
	return false
}
