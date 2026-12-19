package model

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
)

// ProbeVision checks the final answer, not just acceptance of image input.
func (c *Client) ProbeVision(ctx context.Context, id string) (bool, error) {
	const size = 80
	const letters = "RGBY"
	palette := [...]color.RGBA{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}, {255, 255, 0, 255}}
	var answer [8]byte
	rand.Read(answer[:])
	img := image.NewRGBA(image.Rect(0, 0, size*len(answer), size))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	for i, b := range answer {
		idx := int(b) % len(palette)
		answer[i] = letters[idx]
		square := image.Rect(i*size, 0, (i+1)*size, size).Inset(4)
		draw.Draw(img, square, image.NewUniform(palette[idx]), image.Point{}, draw.Src)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return false, err
	}
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	msg := Message{Role: "user", ContentParts: []ContentPart{
		{Type: "text", Text: "Read the eight squares from left to right, including repeats. Use R for red, G for green, B for blue and Y for yellow. Reply with only eight letters, no spaces."},
		{Type: "image_url", ImageURL: &ImageURL{URL: url}},
	}}
	resp, err := c.streamOnce(ctx, ChatRequest{Model: id, Messages: []Message{msg}, probeTokens: 64}, nil, nil)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(resp.Content), string(answer[:])), nil
}
