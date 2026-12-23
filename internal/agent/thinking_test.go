package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/king-ly01/lyon-business/internal/model"
)

func TestPureReasoningWatchdogSSE(t *testing.T) {
	t.Setenv("LYON_MAX_THINK_SECS", "1")
	for _, api := range []string{"chat", "responses"} {
		t.Run(api, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Effort    string                  `json:"reasoning_effort"`
					Reasoning struct{ Effort string } `json:"reasoning"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				n := hits.Add(1)
				effort := body.Effort + body.Reasoning.Effort
				if (n == 1 && effort != "high") || (n == 2 && effort != "medium") || n > 2 {
					t.Errorf("request %d: effort %q", n, effort)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if api == "responses" {
					fmt.Fprint(w, `data: {"type":"response.reasoning_summary_text.delta","delta":"stale"}`+"\n\n")
				} else if n == 1 {
					fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning_content":"stale"}}],"usage":{"total_tokens":7}}`+"\n\n")
				} else {
					fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning":"fresh","content":"answer"}}]}`+"\n\ndata: [DONE]\n\n")
					return
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done() // no EOF, terminal marker or text to release the gate
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			client := model.NewClient(srv.URL, "", api, "en")
			req := model.ChatRequest{Model: "mock", ReasoningEffort: "high"}
			var events []model.StreamEvent
			resets := 0
			resp, err := streamWithThinkLimit(ctx, client, req, func(ev model.StreamEvent) {
				events = append(events, ev)
			}, func() { resets++ })
			if ctx.Err() != nil || resets != 1 || hits.Load() != 2 {
				t.Fatalf("parent=%v resets=%d hits=%d err=%v", ctx.Err(), resets, hits.Load(), err)
			}
			if api == "responses" {
				if !errors.Is(err, errThinkTimeout) || len(events) != 0 || resp != nil {
					t.Fatalf("second timeout: resp=%+v events=%v err=%v", resp, events, err)
				}
				return
			}
			want := []model.StreamEvent{{Type: model.StreamThinking, Delta: "fresh"}, {Type: model.StreamText, Delta: "answer"}}
			if err != nil || resp.Content != "answer" || !slices.Equal(events, want) {
				t.Fatalf("retry: resp=%+v events=%v err=%v", resp, events, err)
			}
		})
	}
}
