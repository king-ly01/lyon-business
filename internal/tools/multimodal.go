package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type mediaOptions struct {
	Sheet  *int     `json:"sheet_index"`
	Cells  string   `json:"visible_cells"`
	Layers []string `json:"content_layers"`
	Start  *int     `json:"start_page"`
	End    *int     `json:"end_page"`
	Frame  *float64 `json:"frame_seconds"`
}

func (o mediaOptions) layer(name string, def bool) bool {
	return len(o.Layers) == 0 && def || slices.Contains(o.Layers, name)
}
func imageSize(data []byte) string {
	if m, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		return fmt.Sprintf(", %dx%d", m.Width, m.Height)
	}
	if len(data) >= 30 && string(data[8:12]) == "WEBP" {
		var x, y int
		switch string(data[12:16]) {
		case "VP8X":
			x = 1 + int(binary.LittleEndian.Uint32(data[24:])&0xffffff)
			y = 1 + int(binary.LittleEndian.Uint32(data[26:])>>8)
		case "VP8 ":
			x = int(binary.LittleEndian.Uint16(data[26:]) & 16383)
			y = int(binary.LittleEndian.Uint16(data[28:]) & 16383)
		case "VP8L":
			v := binary.LittleEndian.Uint32(data[21:])
			x = int(v&16383) + 1
			y = int(v>>14&16383) + 1
		}
		if x*y > 0 {
			return fmt.Sprintf(", %dx%d", x, y)
		}
	}
	return ""
}
func readMedia(ctx context.Context, f *os.File, info os.FileInfo, opt mediaOptions) (RichOutput, bool, error) {
	ext := strings.ToLower(filepath.Ext(f.Name()))
	switch ext {
	case ".docx", ".xlsx", ".pptx", ".ods", ".odt", ".odp":
		s, err := readOffice(f, info.Size(), ext, opt)
		return RichOutput{Text: s}, true, err
	case ".pdf", ".mp4", ".m4v", ".avi", ".mov", ".webm", ".mkv", ".mp3", ".m4a", ".wav", ".flac", ".aac", ".ogg", ".opus":
	default:
		return RichOutput{}, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Only pass the already authorized file descriptor. Never reopen an untrusted
	// path or allow a container's embedded URLs to load other resources.
	run := func(name string, args ...string) ([]byte, error) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Stdin = f
		var out mediaBuffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return out.data.Bytes(), nil
	}
	var res RichOutput
	attach := func(data []byte) error {
		if !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
			return errors.New("no PNG frame for requested page/time")
		}
		res.Images = append(res.Images, ImageAttachment{MIMEType: "image/png", Base64Data: base64.StdEncoding.EncodeToString(data)})
		return nil
	}
	if ext != ".pdf" {
		const secure = "-protocol_whitelist"
		data, err := run("ffprobe", "-v", "error", secure, "pipe", "-show_format", "-show_streams", "-of", "json", "pipe:0")
		if err != nil {
			return res, true, err
		}
		res.Text = string(data)
		if opt.Frame != nil || opt.layer("frame", false) {
			at := 0.0
			if opt.Frame != nil {
				at = *opt.Frame
			}
			if at < 0 {
				return res, true, errors.New("negative frame_seconds")
			}
			data, err = run("ffmpeg", "-v", "error", secure, "pipe", "-i", "pipe:0", "-ss", strconv.FormatFloat(at, 'f', 3, 64), "-frames:v", "1", "-vf", "scale=1280:720:force_original_aspect_ratio=decrease", "-f", "image2pipe", "-vcodec", "png", "pipe:1")
			if err == nil {
				err = attach(data)
			}
		}
		return res, true, err
	}
	start, end := 1, 0
	if opt.Start != nil {
		start = *opt.Start
	}
	if opt.End != nil {
		end = *opt.End
	}
	images := opt.layer("page_image", false)
	if start < 1 || opt.End != nil && end < start || images && end-start >= 8 {
		return res, true, errors.New("invalid page range (max 8 images)")
	}
	if opt.layer("page_text", true) {
		args := []string{"-f", strconv.Itoa(start)}
		if end > 0 {
			args = append(args, "-l", strconv.Itoa(end))
		}
		data, err := run("pdftotext", append(args, "-", "-")...)
		if err != nil || len(bytes.TrimSpace(data)) == 0 {
			data, _ = io.ReadAll(io.NewSectionReader(f, 0, 16<<20))
			res.Text = pdfLiterals(data, start, end)
			if res.Text == "" && !images && err != nil {
				return res, true, err
			}
		} else {
			res.Text = string(data)
		}
	}
	if images {
		for i := start; ; i++ {
			data, err := run("pdftoppm", "-png", "-singlefile", "-scale-to", "1440", "-f", strconv.Itoa(i), "-l", strconv.Itoa(i), "-")
			if err == nil {
				err = attach(data)
			}
			if err != nil {
				return res, true, err
			}
			if i >= end {
				break
			}
		}
		res.Text += fmt.Sprintf("\nPDF: %d page image(s), starting at page %d", len(res.Images), start)
	}
	return res, true, ctx.Err()
}

type mediaBuffer struct{ data bytes.Buffer }

func (b *mediaBuffer) Write(data []byte) (int, error) {
	if b.data.Len()+len(data) > 4<<20 {
		return 0, errors.New("media output exceeds 4 MiB")
	}
	return b.data.Write(data)
}

// Fallback for simple PDFs with literal strings in uncompressed text blocks.
var pdfTextTokens = regexp.MustCompile(`(?s)\bBT\b(.*?)\bET\b`)
var pdfLiteral = regexp.MustCompile(`\((?:\\.|[^()\\])*\)`)

func pdfLiterals(data []byte, start, end int) string {
	var b strings.Builder
	page := 0
	for _, stream := range bytes.Split(data, []byte("endstream")) {
		blocks := pdfTextTokens.FindAllSubmatch(stream, -1)
		if len(blocks) == 0 {
			continue
		}
		page++
		if page < start || end != 0 && page > end {
			continue
		}
		for _, block := range blocks {
			for _, match := range pdfLiteral.FindAll(block[1], -1) {
				b.Write(match[1 : len(match)-1])
				b.WriteByte(' ')
			}
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}
