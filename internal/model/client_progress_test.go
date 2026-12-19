package model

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
)

func TestProgressIndependentOfRetryGate(t *testing.T) {
	for _, tc := range []struct{ api, reasoning, tool, text string }{
		{"chat", `{"choices":[{"delta":{"reasoning_content":"thought"}}]}`, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","function":{"name":"read_file"}}]}}]}`, `{"choices":[{"delta":{"content":"answer"}}]}`},
		{"responses", `{"type":"response.reasoning_summary_text.delta","delta":"thought"}`, `{"type":"response.output_item.added","item":{"type":"function_call","id":"call","name":"read_file"}}`, `{"type":"response.output_text.delta","delta":"answer"}`},
	} {
		t.Run(tc.api, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", tc.reasoning, tc.reasoning)
				switch hits.Add(1) {
				case 1:
					fmt.Fprintf(w, "data: %s\n\n", tc.tool) // tool progress must not commit a truncated attempt
				case 2:
					fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", tc.text)
				}
			}))
			defer srv.Close()
			client := NewClient(srv.URL, "", tc.api, "en")
			client.MaxRetries = 1
			client.RetryBaseDelay = time.Millisecond
			var order []string
			resp, err := client.StreamChatWithProgress(context.Background(), ChatRequest{Model: "mock"}, func(ev StreamEvent) {
				order = append(order, ev.Delta)
			}, func(p StreamProgress) {
				order = append(order, map[StreamProgress]string{ProgressReasoning: "start", ProgressOutput: "stop", ProgressEnd: "end"}[p])
			})
			want := []string{"start", "stop", "end", "start", "stop", "thought", "thought", "answer", "end"}
			if err != nil || hits.Load() != 2 || !slices.Equal(order, want) || resp.Content != "answer" || len(resp.ToolCalls) != 0 {
				t.Fatalf("hits=%d order=%v resp=%+v err=%v", hits.Load(), order, resp, err)
			}
		})
	}
}

func TestReasoningTimerAfterModelFallback(t *testing.T) {
	for _, tc := range []struct{ api, reasoning string }{
		{"chat", `{"choices":[{"delta":{"reasoning_content":"thought"}}]}`},
		{"responses", `{"type":"response.reasoning_summary_text.delta","delta":"thought"}`},
	} {
		t.Run(tc.api, func(t *testing.T) {
			var primary, backup atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Model string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch req.Model {
				case "primary":
					primary.Add(1)
					w.WriteHeader(http.StatusTooManyRequests)
				case "backup":
					backup.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\n", tc.reasoning)
					w.(http.Flusher).Flush()
					<-r.Context().Done() // No text or terminal marker to flush the event gate.
				default:
					t.Errorf("unexpected model %q", req.Model)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := NewClient(srv.URL, "", tc.api, "en")
			client.RetryBaseDelay = time.Millisecond
			var switches []string
			client.ConfigureFallback("primary", []string{"backup"}, func(from, to string) {
				switches = append(switches, from+"->"+to)
			}, nil)
			var phases []StreamProgress
			var timer *time.Timer
			_, err := client.StreamChatWithProgress(ctx, ChatRequest{Model: "primary"}, func(ev StreamEvent) {
				t.Errorf("uncommitted event: %+v", ev)
			}, func(p StreamProgress) {
				phases = append(phases, p)
				if p == ProgressReasoning {
					timer = time.AfterFunc(10*time.Millisecond, cancel)
				} else if timer != nil {
					timer.Stop()
				}
			})
			if !errors.Is(err, context.Canceled) || !slices.Equal(phases, []StreamProgress{ProgressReasoning, ProgressEnd}) {
				t.Errorf("phases=%v err=%v", phases, err)
			}
			if primary.Load() != 1 || backup.Load() != 1 || !slices.Equal(switches, []string{"primary->backup"}) {
				t.Errorf("primary=%d backup=%d switches=%v", primary.Load(), backup.Load(), switches)
			}
		})
	}
}
