package model

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProbeVisionReadsPixels(t *testing.T) {
	for _, api := range []string{"chat", "responses"} {
		t.Run(api, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				key, kind, limit := "messages", "image_url", "max_tokens"
				if api == "responses" {
					key, kind, limit = "input", "input_image", "max_output_tokens"
				}
				var messages []struct {
					Content []struct {
						Type, Text string
						Image      json.RawMessage `json:"image_url"`
					}
				}
				if json.Unmarshal(body[key], &messages) != nil || len(messages) != 1 || len(messages[0].Content) != 2 || string(body[limit]) != "64" {
					t.Error("bad probe request")
					return
				}
				parts := messages[0].Content
				var url string
				if api == "chat" {
					var image ImageURL
					if err := json.Unmarshal(parts[1].Image, &image); err != nil {
						t.Error(err)
						return
					}
					url = image.URL
				} else if err := json.Unmarshal(parts[1].Image, &url); err != nil {
					t.Error(err)
					return
				}
				data, ok := strings.CutPrefix(url, "data:image/png;base64,")
				if !ok || parts[1].Type != kind {
					t.Error("missing inline PNG")
					return
				}
				img, err := png.Decode(base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)))
				if err != nil {
					t.Error(err)
					return
				}
				colors := map[color.RGBA]string{{255, 0, 0, 255}: "R", {0, 255, 0, 255}: "G", {0, 0, 255, 255}: "B", {255, 255, 0, 255}: "Y"}
				answer := ""
				for i := 0; i < 8; i++ {
					pixel := img.At((2*i+1)*img.Bounds().Dx()/16, img.Bounds().Dy()/2)
					answer += colors[color.RGBAModel.Convert(pixel).(color.RGBA)]
				}
				if len(answer) != 8 || strings.Contains(parts[0].Text, answer) {
					t.Error("ambiguous or disclosed answer")
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if api == "responses" {
					fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\ndata: {\"type\":\"response.completed\"}\n\n", answer)
				} else {
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\ndata: [DONE]\n\n", answer)
				}
			}))
			defer srv.Close()
			client := NewClient(srv.URL, "", api, "en").CloneWithMaxRetries(0)
			ok, err := client.ProbeVision(context.Background(), "test")
			if !ok || err != nil {
				t.Fatalf("match=%v err=%v", ok, err)
			}
		})
	}
}
