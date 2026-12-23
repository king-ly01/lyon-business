package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

var trimmedMarkerPattern = regexp.MustCompile(`\n\.\.\.\[trimmed (\d+) chars\]\.\.\.\n`)

func cloneMessages(msgs []model.Message) []model.Message {
	return append([]model.Message(nil), msgs...)
}

// prunableHistory builds a 13 message exchange whose three 5000 rune tool
// bodies (tool call ids a, b, c) all sit before the recent split at index 9.
func prunableHistory(bodyChars int) []model.Message {
	body := "HEAD<" + strings.Repeat("x", bodyChars-10) + ">TAIL"
	assistantCall := func(id string) model.Message {
		return model.Message{
			Role:      "assistant",
			ToolCalls: []model.ToolCall{makeToolCall(id, "read_file", `{"path":"notes.txt"}`)},
		}
	}
	toolResult := func(id string) model.Message {
		return model.Message{Role: "tool", ToolCallID: id, Name: "read_file", Content: body}
	}
	return []model.Message{
		{Role: "user", Content: "please read the notes"},
		assistantCall("a"),
		toolResult("a"),
		{Role: "user", Content: "continue"},
		assistantCall("b"),
		toolResult("b"),
		{Role: "user", Content: "and now"},
		assistantCall("c"),
		toolResult("c"),
		{Role: "assistant", Content: "done reading"},
		{Role: "user", Content: "thanks"},
		{Role: "assistant", Content: "welcome"},
		{Role: "user", Content: "final question"},
	}
}

func TestTrimHeadTail(t *testing.T) {
	isolateAgentTest(t)

	t.Run("keeps input within the limit", func(t *testing.T) {
		for _, maxChars := range []int{0, 1, 5} {
			for _, s := range []string{"", "ab", "漢字ひらがな"} {
				if utf8.RuneCountInString(s) > maxChars {
					continue
				}
				if got := TrimHeadTail(s, maxChars); got != s {
					t.Errorf("TrimHeadTail(%q, %d) = %q, want unchanged", s, maxChars, got)
				}
			}
		}
	})

	t.Run("non positive limit yields nothing", func(t *testing.T) {
		for _, maxChars := range []int{0, -1, -1000} {
			if got := TrimHeadTail("anything", maxChars); got != "" {
				t.Errorf("TrimHeadTail(…, %d) = %q, want empty", maxChars, got)
			}
		}
	})

	t.Run("marker reports the exact trimmed count", func(t *testing.T) {
		// The marker is 24 + digits runes wide, so 26 runes for a two digit count:
		// 60 - 26 = 34 kept runes split 17/17 with 66 dropped.
		s := strings.Repeat("x", 100)
		want := s[:17] + "\n...[trimmed 66 chars]...\n" + s[len(s)-17:]
		if got := TrimHeadTail(s, 60); got != want {
			t.Errorf("TrimHeadTail(100 runes, 60) = %q, want %q", got, want)
		}

		// The count crosses a digit boundary while settling (125 -> 127).
		s = strings.Repeat("x", 200)
		want = s[:36] + "\n...[trimmed 127 chars]...\n" + s[len(s)-37:]
		if got := TrimHeadTail(s, 100); got != want {
			t.Errorf("TrimHeadTail(200 runes, 100) = %q, want %q", got, want)
		}
	})

	t.Run("multi byte runes are never split", func(t *testing.T) {
		s := strings.Repeat("漢", 300)
		got := TrimHeadTail(s, 100)
		want := strings.Repeat("漢", 36) + "\n...[trimmed 227 chars]...\n" + strings.Repeat("漢", 37)
		if got != want {
			t.Errorf("TrimHeadTail(300 CJK runes, 100) = %q, want %q", got, want)
		}
		if !utf8.ValidString(got) || utf8.RuneCountInString(got) != 100 {
			t.Errorf("result is not 100 valid runes: %q", got)
		}
	})

	t.Run("marker alone fills the limit", func(t *testing.T) {
		if got := TrimHeadTail(strings.Repeat("x", 90), 26); got != "\n...[trimmed 90 chars]...\n" {
			t.Errorf("TrimHeadTail(90 runes, 26) = %q, want marker only", got)
		}
		if got := utf8.RuneCountInString(TrimHeadTail(strings.Repeat("x", 90), 25)); got != 25 {
			t.Errorf("one rune below the marker width produced %d runes, want 25", got)
		}
	})

	t.Run("prefix when the marker cannot fit", func(t *testing.T) {
		s := strings.Repeat("x", 100)
		for _, maxChars := range []int{1, 9, 24, 25} {
			if got := TrimHeadTail(s, maxChars); got != s[:maxChars] {
				t.Errorf("TrimHeadTail(100 runes, %d) = %q, want %d leading runes", maxChars, got, maxChars)
			}
		}
	})

	t.Run("every limit stays within budget with an accurate count", func(t *testing.T) {
		s := "HEAD" + strings.Repeat("a", 300) + "中" + strings.Repeat("b", 120) + "TAIL"
		runes := []rune(s)
		total := len(runes)
		for maxChars := 1; maxChars <= total+3; maxChars++ {
			got := TrimHeadTail(s, maxChars)
			if !utf8.ValidString(got) {
				t.Fatalf("limit %d: result is not valid UTF-8: %q", maxChars, got)
			}
			if n := utf8.RuneCountInString(got); n > maxChars {
				t.Fatalf("limit %d: result has %d runes: %q", maxChars, n, got)
			}
			if maxChars >= total {
				if got != s {
					t.Fatalf("limit %d: want the unchanged input, got %q", maxChars, got)
				}
				continue
			}
			loc := trimmedMarkerPattern.FindStringSubmatchIndex(got)
			if loc == nil {
				if got != string(runes[:maxChars]) {
					t.Fatalf("limit %d: without a marker want the leading runes, got %q", maxChars, got)
				}
				if maxChars > 40 {
					t.Fatalf("limit %d: expected a marker, got %q", maxChars, got)
				}
				continue
			}
			if strings.Count(got, "[trimmed ") != 1 {
				t.Fatalf("limit %d: want exactly one marker, got %q", maxChars, got)
			}
			trimmed, err := strconv.Atoi(got[loc[2]:loc[3]])
			if err != nil {
				t.Fatalf("limit %d: marker count is not a number: %q", maxChars, got)
			}
			head, marker, tail := got[:loc[0]], got[loc[0]:loc[1]], got[loc[1]:]
			kept := utf8.RuneCountInString(head) + utf8.RuneCountInString(tail)
			if trimmed != total-kept {
				t.Fatalf("limit %d: marker says %d trimmed but %d runes were dropped: %q", maxChars, trimmed, total-kept, got)
			}
			if kept+utf8.RuneCountInString(marker) != maxChars {
				t.Fatalf("limit %d: result is %d runes, want the full budget: %q", maxChars, kept+utf8.RuneCountInString(marker), got)
			}
			if !strings.HasPrefix(s, head) || !strings.HasSuffix(s, tail) {
				t.Fatalf("limit %d: head/tail are not the ends of the input: %q", maxChars, got)
			}
			if kept > total {
				t.Fatalf("limit %d: head and tail overlap: %q", maxChars, got)
			}
			if diff := utf8.RuneCountInString(head) - utf8.RuneCountInString(tail); diff < -1 || diff > 1 {
				t.Fatalf("limit %d: halves are not balanced (%d vs %d runes)", maxChars, utf8.RuneCountInString(head), utf8.RuneCountInString(tail))
			}
		}
	})

	t.Run("default tool output bound", func(t *testing.T) {
		if DefaultAutoCompactTokens != 65_536 || DefaultMaxToolOutputChars != 24_000 || DefaultAutoCompactChars != 262_144 {
			t.Fatalf("defaults = %d / %d / %d, want 65536 / 24000 / 262144", DefaultAutoCompactTokens, DefaultMaxToolOutputChars, DefaultAutoCompactChars)
		}
		got := TrimHeadTail(strings.Repeat("y", 100_000), DefaultMaxToolOutputChars)
		if n := utf8.RuneCountInString(got); n != DefaultMaxToolOutputChars {
			t.Fatalf("rune count = %d, want %d", n, DefaultMaxToolOutputChars)
		}
		if !strings.HasPrefix(got, "yyyy") || !strings.HasSuffix(got, "yyyy") || !strings.Contains(got, "[trimmed 76029 chars]") {
			t.Fatalf("unexpected bounded tool output: %q", got[:8]+"…"+got[len(got)-8:])
		}
	})
}

func TestAutoCompactIgnoresLocalThinking(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	msgs := prunableHistory(100)
	chars, tokens := estimateMessageChars(msgs), EstimateTokens(msgs)
	before := msgs[1]
	msgs[1].LyonThinking = strings.Repeat("思", 1<<20)
	msgs[1].LyonElapsedMS = 1<<63 - 1
	if messageChars(msgs[1]) != messageChars(before) || messageTokenQuarters(msgs[1]) != messageTokenQuarters(before) ||
		EstimateTokens(msgs) != tokens || overBudget(msgs, chars, tokens) {
		t.Fatal("local thinking changed the prompt budget")
	}
	fs := newFakeServer(t)
	e := &Engine{Messages: cloneMessages(msgs), AutoCompactChars: chars, AutoCompactTokens: tokens, Client: fs.client(), Model: "mock-model"}
	e.maybeAutoCompact(context.Background())
	if fs.callCount() != 0 || !reflect.DeepEqual(e.Messages, msgs) {
		t.Fatal("local thinking triggered compaction")
	}
}

func TestEstimateTokens(t *testing.T) {
	isolateAgentTest(t)

	image := model.ContentPart{Type: "image_url", ImageURL: &model.ImageURL{URL: "data:image/png;base64,AA=="}}
	cases := []struct {
		name string
		msgs []model.Message
		want int
	}{
		{"empty", nil, 0},
		{"ascii rounds to a quarter token", []model.Message{{Role: "user", Content: "abcd"}}, 5},
		{"short ascii still pays the framing", []model.Message{{Role: "user", Content: "a"}}, 4},
		{"fractional tokens pool across messages", []model.Message{{Content: "ab"}, {Content: "cd"}}, 9},
		{"han", []model.Message{{Content: "漢字"}}, 6},
		{"hiragana", []model.Message{{Content: "ひらがな"}}, 8},
		{"katakana", []model.Message{{Content: "カタカナ"}}, 8},
		{"hangul", []model.Message{{Content: "한국어"}}, 7},
		{"mixed scripts", []model.Message{{Content: "a漢b字"}}, 7},
		{"cjk punctuation costs a quarter token", []model.Message{{Content: "，。"}}, 5},
		{"reasoning content", []model.Message{{Content: "ab", ReasoningContent: "cd"}}, 5},
		{"tool call names and arguments", []model.Message{{ToolCalls: []model.ToolCall{{Function: model.FunctionCall{Name: "ab", Arguments: "cd"}}}}}, 5},
		{"content parts", []model.Message{{ContentParts: []model.ContentPart{{Type: "text", Text: "abcd"}}}}, 5},
		{"one image", []model.Message{{ContentParts: []model.ContentPart{{Type: "text", Text: "abcd"}, image}}}, 1005},
		{"two images", []model.Message{{ContentParts: []model.ContentPart{image, image}}}, 2004},
		{"large ascii message", []model.Message{{Content: strings.Repeat("a", 1000)}}, 254},
		{"large cjk message", []model.Message{{Content: strings.Repeat("漢", 1000)}}, 1004},
		{"whole history", []model.Message{{Role: "system", Content: strings.Repeat("s", 400)}, {Role: "user", Content: "你好"}, {Role: "assistant", ContentParts: []model.ContentPart{image}}}, 12 + 100 + 2 + 1000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EstimateTokens(tc.msgs); got != tc.want {
				t.Errorf("EstimateTokens() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestMaybeAutoCompactTriggerBudgets(t *testing.T) {
	isolateAgentTest(t)

	msgs := make([]model.Message, 8)
	for i := range msgs {
		msgs[i] = model.Message{Role: "user", Content: strings.Repeat("v", 100)}
	}
	// 800 chars and 32 + 200 = 232 estimated tokens.
	cases := []struct {
		name   string
		chars  int
		tokens int
		want   bool
	}{
		{"default budgets leave small histories alone", 0, 0, false},
		{"char budget exceeded", 500, 0, true},
		{"char budget exactly reached", 800, 0, false},
		{"token budget exceeded", 0, 200, true},
		{"token budget exactly reached", 0, 232, false},
		{"tokens exceeded while chars fit", 1000, 200, true},
		{"chars exceeded while tokens fit", 500, 1000, true},
		{"both fit", 1000, 1000, false},
		{"negative char budget is disabled", -1, 1000, false},
		{"negative token budget is disabled", 1000, -1, false},
		{"both negative fall back to both defaults", -5, -5, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeServer(t, respondChat("summary", "", nil, model.Usage{}))
			e := &Engine{
				Client:            fs.client(),
				Model:             "mock-model",
				Messages:          cloneMessages(msgs),
				AutoCompactChars:  tc.chars,
				AutoCompactTokens: tc.tokens,
			}
			e.maybeAutoCompact(context.Background())

			if got := fs.callCount() == 1; got != tc.want {
				t.Fatalf("compacted = %v, want %v (model calls = %d)", got, tc.want, fs.callCount())
			}
			if !tc.want {
				if !reflect.DeepEqual(e.Messages, msgs) {
					t.Errorf("history changed without a trigger:\n%+v", e.Messages)
				}
				return
			}
			if fs.callCount() != 1 {
				t.Fatalf("model calls = %d, want 1", fs.callCount())
			}
			if len(e.Messages) != 5 || e.Messages[0].Role != "system" || e.Messages[0].Content != "summary" {
				t.Fatalf("unexpected compacted history:\n%+v", e.Messages)
			}
			if !reflect.DeepEqual(e.Messages[1:], msgs[4:]) {
				t.Errorf("recent messages = %+v, want %+v", e.Messages[1:], msgs[4:])
			}
		})
	}

	t.Run("six messages never trigger", func(t *testing.T) {
		fs := newFakeServer(t, respondChat("summary", "", nil, model.Usage{}))
		msgs := make([]model.Message, 6)
		for i := range msgs {
			msgs[i] = model.Message{Role: "user", Content: strings.Repeat("v", 10_000)}
		}
		e := &Engine{Client: fs.client(), Model: "mock-model", Messages: msgs, AutoCompactChars: 10, AutoCompactTokens: 10}
		e.maybeAutoCompact(context.Background())
		if fs.callCount() != 0 || !reflect.DeepEqual(e.Messages, msgs) {
			t.Errorf("short history was compacted (model calls = %d)", fs.callCount())
		}
	})
}

func TestMaybeAutoCompactDefaultBudgetCountsDenseScripts(t *testing.T) {
	isolateAgentTest(t)

	history := func(content string) []model.Message {
		msgs := make([]model.Message, 8)
		for i := range msgs {
			msgs[i] = model.Message{Role: "user", Content: content}
		}
		return msgs
	}
	// expectCompacted asserts that an engine without configured budgets turned
	// history into the model summary plus the four most recent messages.
	expectCompacted := func(t *testing.T, fs *fakeServer, e *Engine, history []model.Message, summary string) {
		t.Helper()
		if fs.callCount() != 1 {
			t.Fatalf("model calls = %d, want 1", fs.callCount())
		}
		if len(e.Messages) != 5 || e.Messages[0].Role != "system" || e.Messages[0].Content != summary {
			t.Fatalf("unexpected compacted history:\n%+v", e.Messages)
		}
		if !reflect.DeepEqual(e.Messages[1:], history[4:]) {
			t.Errorf("recent messages = %+v, want %+v", e.Messages[1:], history[4:])
		}
	}

	t.Run("dense cjk crosses the token default only", func(t *testing.T) {
		// 216000 bytes, below the character default, and 8 x 9004 = 72032
		// estimated tokens, above the token default.
		dense := history(strings.Repeat("漢", 9_000))
		if chars, tokens := estimateMessageChars(dense), EstimateTokens(dense); chars >= DefaultAutoCompactChars || tokens <= DefaultAutoCompactTokens {
			t.Fatalf("fixture = %d chars / %d tokens, want under %d chars and over %d tokens", chars, tokens, DefaultAutoCompactChars, DefaultAutoCompactTokens)
		}
		fs := newFakeServer(t, respondChat("dense summary", "", nil, model.Usage{}))
		e := &Engine{Client: fs.client(), Model: "mock-model", Messages: cloneMessages(dense)}
		e.maybeAutoCompact(context.Background())
		expectCompacted(t, fs, e, dense, "dense summary")
		if !strings.Contains(string(fs.requestBody(0)), "漢") {
			t.Errorf("summarizer request does not carry the dense transcript:\n%s", fs.requestBody(0))
		}
	})

	t.Run("wide cyrillic crosses the character default only", func(t *testing.T) {
		// 320000 bytes, above the character default, and 8 x 5004 = 40032
		// estimated tokens, below the token default.
		wide := history(strings.Repeat("д", 20_000))
		if chars, tokens := estimateMessageChars(wide), EstimateTokens(wide); chars < DefaultAutoCompactChars || tokens > DefaultAutoCompactTokens {
			t.Fatalf("fixture = %d chars / %d tokens, want over %d chars and under %d tokens", chars, tokens, DefaultAutoCompactChars, DefaultAutoCompactTokens)
		}
		fs := newFakeServer(t, respondChat("wide summary", "", nil, model.Usage{}))
		e := &Engine{Client: fs.client(), Model: "mock-model", Messages: cloneMessages(wide)}
		e.maybeAutoCompact(context.Background())
		expectCompacted(t, fs, e, wide, "wide summary")
	})

	t.Run("moderate ascii stays", func(t *testing.T) {
		// 100000 chars and 8 x 3129 = 25032 estimated tokens, under both defaults.
		moderate := history(strings.Repeat("a", 12_500))
		if chars, tokens := estimateMessageChars(moderate), EstimateTokens(moderate); chars >= DefaultAutoCompactChars || tokens >= DefaultAutoCompactTokens {
			t.Fatalf("fixture = %d chars / %d tokens, want under %d chars and under %d tokens", chars, tokens, DefaultAutoCompactChars, DefaultAutoCompactTokens)
		}
		fs := newFakeServer(t, respondChat("unexpected summary", "", nil, model.Usage{}))
		e := &Engine{Client: fs.client(), Model: "mock-model", Messages: cloneMessages(moderate)}
		e.maybeAutoCompact(context.Background())
		if fs.callCount() != 0 {
			t.Fatalf("model calls = %d, want 0", fs.callCount())
		}
		if !reflect.DeepEqual(e.Messages, moderate) {
			t.Errorf("history changed without a trigger:\n%+v", e.Messages)
		}
	})

	t.Run("ascii over the character default", func(t *testing.T) {
		// 800000 chars, above the character default.
		bulky := history(strings.Repeat("a", 100_000))
		if chars := estimateMessageChars(bulky); chars < DefaultAutoCompactChars {
			t.Fatalf("fixture = %d chars, want over %d", chars, DefaultAutoCompactChars)
		}
		fs := newFakeServer(t, respondChat("bulky summary", "", nil, model.Usage{}))
		e := &Engine{Client: fs.client(), Model: "mock-model", Messages: cloneMessages(bulky)}
		e.maybeAutoCompact(context.Background())
		expectCompacted(t, fs, e, bulky, "bulky summary")
	})
}

func TestAutoCompactLimits(t *testing.T) {
	isolateAgentTest(t)

	cases := []struct {
		name       string
		chars      int
		tokens     int
		wantChars  int
		wantTokens int
	}{
		{"unset applies both defaults", 0, 0, DefaultAutoCompactChars, DefaultAutoCompactTokens},
		{"negative applies both defaults", -1, -1, DefaultAutoCompactChars, DefaultAutoCompactTokens},
		{"char budget alone", 5000, 0, 5000, 0},
		{"token budget alone", 0, 5000, 0, 5000},
		{"negative char budget is disabled", -1, 5000, 0, 5000},
		{"negative token budget is disabled", 5000, -1, 5000, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			charLimit, tokenLimit := (&Engine{AutoCompactChars: tc.chars, AutoCompactTokens: tc.tokens}).autoCompactLimits()
			if charLimit != tc.wantChars || tokenLimit != tc.wantTokens {
				t.Errorf("autoCompactLimits() = (%d, %d), want (%d, %d)", charLimit, tokenLimit, tc.wantChars, tc.wantTokens)
			}
		})
	}
}

func TestCompactionReasoningEffort(t *testing.T) {
	isolateAgentTest(t)

	t.Run("effort per model", func(t *testing.T) {
		cases := []struct {
			model string
			want  string
		}{
			{"o3-mini", "low"},
			{"deepseek-reasoner", "low"},
			{"gpt-5.2", "low"},
			{"gpt-4o", "none"},
			{"deepseek-chat", "none"},
			{"mock-model", "none"},
			{"O1", "low"},
			{"o4-mini", "low"},
			{"openai/o3", "low"},
			{"deepseek-ai/DeepSeek-R1-Distill-Qwen-7B", "low"},
			{"Qwen/QwQ-32B", "low"},
			{"kimi-k2-thinking", "low"},
			{"glm-4.5-air", "low"},
			{"GLM-5", "low"},
			{"moonshotai/Kimi-K2-0905-preview", "low"},
			{"proto1", "none"},
			{"gpt-4o1", "none"},
			{"llama3.1-8b", "none"},
			{"claude-sonnet-4-5", "low"},
			{"", "none"},
		}
		for _, tc := range cases {
			name := tc.model
			if name == "" {
				name = "empty id"
			}
			t.Run(name, func(t *testing.T) {
				if got := CompactionReasoningEffort(tc.model); got != tc.want {
					t.Errorf("CompactionReasoningEffort(%q) = %q, want %q", tc.model, got, tc.want)
				}
			})
		}
	})

	t.Run("summarizer wire payload", func(t *testing.T) {
		respondResponses := func(text string) fakeResponseFunc {
			return func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", text)
				_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":2,\"total_tokens\":7}}}\n\n")
			}
		}
		cases := []struct {
			model string
			want  string // effort on the wire; "" sends no reasoning field at all
		}{
			{"o3-mini", "low"},
			{"deepseek-reasoner", ""},
			{"gpt-5.2", "low"},
			{"gpt-4o", ""},
			{"deepseek-chat", ""},
			{"mock-model", ""},
			{"", ""},
		}
		for _, api := range []string{"chat", "responses"} {
			for _, tc := range cases {
				name := tc.model
				if name == "" {
					name = "empty id"
				}
				t.Run(api+"/"+name, func(t *testing.T) {
					respFn := respondChat("summary", "", nil, model.Usage{})
					if api == "responses" {
						respFn = respondResponses("summary")
					}
					fs := newFakeServer(t, respFn)
					client := fs.client()
					client.API = api
					e := &Engine{Client: client, Model: tc.model}
					if got := e.summarizeWithModel(context.Background(), makeMessages(8)); got != "summary" {
						t.Fatalf("summarizeWithModel() = %q, want %q", got, "summary")
					}
					if fs.callCount() != 1 {
						t.Fatalf("model calls = %d, want 1", fs.callCount())
					}
					body := decodeRequest(t, fs.requestBody(0))
					key, other := "reasoning_effort", "reasoning"
					if api == "responses" {
						key, other = "reasoning", "reasoning_effort"
					}
					got, ok := body[key]
					switch {
					case tc.want == "":
						if ok {
							t.Errorf("%s body must omit %s, got %#v", api, key, got)
						}
					case !ok:
						t.Errorf("%s body lacks %s, want %q", api, key, tc.want)
					case api == "responses":
						if want := map[string]any{"effort": tc.want, "summary": "auto"}; !reflect.DeepEqual(got, want) {
							t.Errorf("reasoning = %#v, want %#v", got, want)
						}
					case got != tc.want:
						t.Errorf("reasoning_effort = %#v, want %q", got, tc.want)
					}
					if got, ok := body[other]; ok {
						t.Errorf("%s body must not carry %s, got %#v", api, other, got)
					}
				})
			}
		}
	})

	t.Run("normal turn leaves reasoning effort unset", func(t *testing.T) {
		fs := newFakeServer(t, respondChat("answer", "", nil, model.Usage{}))
		e := &Engine{Client: fs.client(), Model: "o3-mini"}
		res, err := e.RunTurn(context.Background(), "hello", Hooks{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Response != "answer" || fs.callCount() != 1 {
			t.Fatalf("unexpected RunTurn result: %+v calls=%d", res, fs.callCount())
		}
		body := decodeRequest(t, fs.requestBody(0))
		if _, ok := body["reasoning_effort"]; ok {
			t.Errorf("normal turn must omit reasoning_effort, got %#v", body["reasoning_effort"])
		}
		if _, ok := body["reasoning"]; ok {
			t.Errorf("normal turn must omit reasoning, got %#v", body["reasoning"])
		}
	})
}

func TestInTurnAutoCompactByTokenBudget(t *testing.T) {
	isolateAgentTest(t)

	fs := newFakeServer(t,
		respondChat("Token budget summary.", "", nil, model.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}),
		respondChat("Final answer.", "", nil, model.Usage{}),
	)
	history := make([]model.Message, 8)
	for i := range history {
		history[i] = model.Message{Role: "user", Content: fmt.Sprintf("old message %d %s", i, strings.Repeat("verbose context ", 10))}
	}
	// About 360 estimated tokens before the new user message, far above the budget.
	e := &Engine{
		Client:            fs.client(),
		Model:             "mock-model",
		Lang:              "en",
		Messages:          history,
		AutoCompactTokens: 60,
	}

	res, err := e.RunTurn(context.Background(), "new question", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "Final answer." {
		t.Fatalf("Response = %q", res.Response)
	}
	if fs.callCount() != 2 {
		t.Fatalf("model calls = %d, want 2 (summary + turn)", fs.callCount())
	}
	second := string(fs.requestBody(1))
	if !strings.Contains(second, "Token budget summary.") {
		t.Fatalf("second request does not carry the summary:\n%s", second)
	}
	// Messages 0-4 were summarized away; 5-7 are the kept recent split.
	for i := 0; i < 5; i++ {
		if strings.Contains(second, fmt.Sprintf("old message %d ", i)) {
			t.Errorf("second request still carries summarized message %d", i)
		}
	}
	for i := 5; i < 8; i++ {
		if !strings.Contains(second, fmt.Sprintf("old message %d ", i)) {
			t.Errorf("second request lost recent message %d", i)
		}
	}
	// Summary, the three kept recent messages, the new question and the reply.
	if len(e.Messages) != 6 || e.Messages[0].Role != "system" || e.Messages[0].Content != "Token budget summary." {
		t.Fatalf("unexpected compacted history:\n%+v", e.Messages)
	}
	if !reflect.DeepEqual(e.Messages[1:4], history[5:]) || e.Messages[5].Content != "Final answer." {
		t.Errorf("kept messages = %+v", e.Messages[1:])
	}
	if res.Usage.TotalTokens != 5 || e.TotalUsage.TotalTokens != 5 {
		t.Errorf("usage = %+v / %+v, want the summarizer usage accounted", res.Usage, e.TotalUsage)
	}
}

func TestAutoCompactPrunesOldestToolBodiesWhenSummarizerFails(t *testing.T) {
	isolateAgentTest(t)

	failing := func(t *testing.T) *fakeServer {
		t.Helper()
		return newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		})
	}
	empty := func(t *testing.T) *fakeServer {
		t.Helper()
		return newFakeServer(t, respondChat("   ", "", nil, model.Usage{}))
	}
	noClient := func(*testing.T) *fakeServer { return nil }

	type scenario struct {
		name     string
		server   func(*testing.T) *fakeServer
		chars    int
		tokens   int
		wantCall bool
	}
	cases := []scenario{
		{"http failure under a char budget", failing, 6000, 0, true},
		{"empty summary under a char budget", empty, 6000, 0, true},
		{"no client under a char budget", noClient, 6000, 0, false},
		{"http failure under a token budget", failing, -1, 1500, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := prunableHistory(5000)
			ws := t.TempDir()
			st, err := store.OpenDir(t.TempDir())
			if err != nil {
				t.Fatalf("store.OpenDir: %v", err)
			}
			meta, err := st.Create(ws, "mock-model", "prune")
			if err != nil {
				t.Fatalf("store.Create: %v", err)
			}
			rev, err := st.ReplaceMessages(meta.ID, orig, meta.Revision)
			if err != nil {
				t.Fatalf("ReplaceMessages: %v", err)
			}

			var fs *fakeServer
			var client *model.Client
			if tc.server != nil {
				fs = tc.server(t)
			}
			if fs != nil {
				client = fs.client()
			}
			e := &Engine{
				Client:            client,
				Model:             "mock-model",
				Store:             st,
				SessionID:         meta.ID,
				StoreRevision:     rev,
				Messages:          cloneMessages(orig),
				AutoCompactChars:  tc.chars,
				AutoCompactTokens: tc.tokens,
			}
			e.maybeAutoCompact(context.Background())

			if fs != nil && (fs.callCount() == 1) != tc.wantCall {
				t.Fatalf("summarizer calls = %d, want %v", fs.callCount(), tc.wantCall)
			}
			if len(e.Messages) != len(orig) {
				t.Fatalf("message count = %d, want %d kept:\n%+v", len(e.Messages), len(orig), e.Messages)
			}

			// Bodies a and b are pruned oldest first; c stays intact because the
			// budget is reached before it.
			for i, id := range []string{"a", "b"} {
				idx := 2 + 3*i
				got := e.Messages[idx]
				want := fmt.Sprintf("[pruned earlier tool output (5000 chars) after summarizer failure]\n%s",
					TrimHeadTail(orig[idx].Content, 200))
				if got.Content != want {
					t.Errorf("tool %s content = %q, want %q", id, got.Content, want)
				}
				for _, want := range []string{"HEAD<", ">TAIL", "[trimmed 4828 chars]"} {
					if !strings.Contains(got.Content, want) {
						t.Errorf("tool %s excerpt missing %q", id, want)
					}
				}
				if got.Role != "tool" || got.ToolCallID != id || got.Name != "read_file" {
					t.Errorf("tool %s metadata changed: %+v", id, got)
				}
			}
			if e.Messages[8].Content != orig[8].Content || !reflect.DeepEqual(e.Messages[8], orig[8]) {
				t.Errorf("tool c should stay intact, got %+v", e.Messages[8])
			}
			for i := range orig {
				if i == 2 || i == 5 {
					continue
				}
				if !reflect.DeepEqual(e.Messages[i], orig[i]) {
					t.Errorf("message %d changed:\ngot  %+v\nwant %+v", i, e.Messages[i], orig[i])
				}
			}
			if e.TotalUsage != (model.Usage{}) {
				t.Errorf("usage = %+v, want zero after a summarizer failure", e.TotalUsage)
			}

			if tc.chars > 0 && estimateMessageChars(e.Messages) > tc.chars {
				t.Errorf("chars = %d, still above the %d budget", estimateMessageChars(e.Messages), tc.chars)
			}
			if tc.tokens > 0 && EstimateTokens(e.Messages) > tc.tokens {
				t.Errorf("tokens = %d, still above the %d budget", EstimateTokens(e.Messages), tc.tokens)
			}
			// Stopping after the first body was not an option.
			onePruned := estimateMessageChars(orig) - messageChars(orig[2]) + messageChars(e.Messages[2])
			if tc.chars > 0 && onePruned <= tc.chars {
				t.Errorf("one pruned body would already fit (%d <= %d); fixture does not prove oldest-first pruning", onePruned, tc.chars)
			}

			loaded, err := st.LoadMessages(meta.ID)
			if err != nil {
				t.Fatalf("LoadMessages: %v", err)
			}
			if !reflect.DeepEqual(loaded, e.Messages) {
				t.Errorf("stored history differs from memory:\nstored=%+v\nmemory=%+v", loaded, e.Messages)
			}
		})
	}
}

func TestAutoCompactNeverPrunesRecentToolBodies(t *testing.T) {
	isolateAgentTest(t)

	bulky := "HEAD<" + strings.Repeat("x", 4990) + ">TAIL"
	orig := []model.Message{
		{Role: "user", Content: "start"},
		{Role: "assistant", ToolCalls: []model.ToolCall{makeToolCall("d", "read_file", `{}`)}},
		{Role: "tool", ToolCallID: "d", Name: "read_file", Content: "ok"},
		{Role: "user", Content: "next"},
		{Role: "assistant", ToolCalls: []model.ToolCall{makeToolCall("e", "read_file", `{}`)}},
		{Role: "tool", ToolCallID: "e", Name: "read_file", Content: bulky},
		{Role: "user", Content: "question"},
		{Role: "assistant", Content: "answer"},
		{Role: "user", Content: "follow up"},
	}
	// The recent split backs off to index 4, so the bulky tool e is kept.
	if got := splitRecentIndex(orig); got != 4 {
		t.Fatalf("splitRecentIndex = %d, want 4", got)
	}
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	})
	e := &Engine{Client: fs.client(), Model: "mock-model", Messages: cloneMessages(orig), AutoCompactChars: 1000}
	e.maybeAutoCompact(context.Background())

	if fs.callCount() != 1 {
		t.Fatalf("model calls = %d, want 1", fs.callCount())
	}
	// The deterministic summary replaces the four older messages; the five
	// recent ones, bulky tool body included, stay verbatim.
	if len(e.Messages) != 6 || e.Messages[0].Role != "system" || !strings.Contains(e.Messages[0].Content, "4 earlier messages compacted") {
		t.Fatalf("expected a deterministic summary fallback:\n%+v", e.Messages)
	}
	if !strings.HasPrefix(e.Messages[0].Content, "[Conversation summary: 4 earlier messages compacted]\n- user: start\n- assistant: tool_calls: read_file\n- tool: ok\n- user: next") {
		t.Errorf("unexpected deterministic summary:\n%s", e.Messages[0].Content)
	}
	if !reflect.DeepEqual(e.Messages[1:], orig[4:]) {
		t.Errorf("recent messages were altered:\ngot  %+v\nwant %+v", e.Messages[1:], orig[4:])
	}
	if e.Messages[2].Content != bulky {
		t.Errorf("recent tool body was pruned: %q", e.Messages[2].Content)
	}
}

func TestAutoCompactFallsBackToDeterministicSummaryWhenPruningIsInsufficient(t *testing.T) {
	isolateAgentTest(t)

	orig := prunableHistory(5000)
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	})
	e := &Engine{Client: fs.client(), Model: "mock-model", Messages: cloneMessages(orig), AutoCompactChars: 10}
	e.maybeAutoCompact(context.Background())

	if fs.callCount() != 1 {
		t.Fatalf("model calls = %d, want 1", fs.callCount())
	}
	if len(e.Messages) != 5 || e.Messages[0].Role != "system" {
		t.Fatalf("expected summary plus the four recent messages:\n%+v", e.Messages)
	}
	summary := e.Messages[0].Content
	if !strings.HasPrefix(summary, "[Conversation summary: 9 earlier messages compacted]\n- user: please read the notes") {
		t.Errorf("unexpected deterministic summary:\n%s", summary)
	}
	for _, want := range []string{"HEAD<", ">TAIL", "[trimmed "} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary line lost the excerpt (%q missing):\n%s", want, summary)
		}
	}
	if !reflect.DeepEqual(e.Messages[1:], orig[9:]) {
		t.Errorf("recent messages = %+v, want %+v", e.Messages[1:], orig[9:])
	}
}

func TestAutoCompactAppliesInMemoryWhenStoreFails(t *testing.T) {
	isolateAgentTest(t)

	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}

	t.Run("model summary", func(t *testing.T) {
		fs := newFakeServer(t, respondChat("summary anyway", "", nil, model.Usage{TotalTokens: 4}))
		msgs := makeMessages(8)
		e := &Engine{Client: fs.client(), Model: "mock-model", Store: st, SessionID: "bad/id", Messages: cloneMessages(msgs), AutoCompactChars: 10}
		e.maybeAutoCompact(context.Background())
		if len(e.Messages) != 5 || e.Messages[0].Content != "summary anyway" || !reflect.DeepEqual(e.Messages[1:], msgs[4:]) {
			t.Fatalf("compaction was not applied in memory:\n%+v", e.Messages)
		}
		if e.TotalUsage.TotalTokens != 4 {
			t.Errorf("usage = %+v, want 4 tokens", e.TotalUsage)
		}
	})

	t.Run("pruned tool bodies", func(t *testing.T) {
		fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		})
		orig := prunableHistory(5000)
		e := &Engine{Client: fs.client(), Model: "mock-model", Store: st, SessionID: "bad/id", Messages: cloneMessages(orig), AutoCompactChars: 6000}
		e.maybeAutoCompact(context.Background())
		if len(e.Messages) != len(orig) || !strings.HasPrefix(e.Messages[2].Content, "[pruned earlier tool output") || e.Messages[8].Content != orig[8].Content {
			t.Fatalf("pruning was not applied in memory:\n%+v", e.Messages)
		}
	})

	t.Run("manual compact keeps returning the store error", func(t *testing.T) {
		fs := newFakeServer(t, respondChat("summary", "", nil, model.Usage{}))
		msgs := makeMessages(8)
		e := &Engine{Client: fs.client(), Model: "mock-model", Store: st, SessionID: "bad/id", Messages: cloneMessages(msgs)}
		before, after, err := e.Compact(context.Background())
		if err == nil || !strings.Contains(err.Error(), "invalid session id") {
			t.Fatalf("Compact err = %v, want the store error", err)
		}
		if before != 8 || after != 8 || !reflect.DeepEqual(e.Messages, msgs) {
			t.Errorf("manual compaction changed memory after a store error: before=%d after=%d\n%+v", before, after, e.Messages)
		}
	})
}

func TestCompactStopsOnContextCancellation(t *testing.T) {
	isolateAgentTest(t)

	orig := prunableHistory(5000)
	ws := t.TempDir()
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "cancel")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	rev, err := st.ReplaceMessages(meta.ID, orig, meta.Revision)
	if err != nil {
		t.Fatalf("ReplaceMessages: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fs := newFakeServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		cancel()
		<-r.Context().Done()
	})
	e := &Engine{
		Client:           fs.client(),
		Model:            "mock-model",
		Store:            st,
		SessionID:        meta.ID,
		StoreRevision:    rev,
		Messages:         cloneMessages(orig),
		AutoCompactChars: 6000,
	}
	e.maybeAutoCompact(ctx)
	if !reflect.DeepEqual(e.Messages, orig) {
		t.Fatalf("cancelled auto compaction changed the history:\n%+v", e.Messages)
	}
	if loaded, err := st.LoadMessages(meta.ID); err != nil || !reflect.DeepEqual(loaded, orig) {
		t.Errorf("stored history changed after cancellation (err = %v)", err)
	}

	e.Messages = cloneMessages(orig)
	before, after, err := e.Compact(ctx)
	if !errors.Is(err, context.Canceled) || before != len(orig) || after != len(orig) {
		t.Fatalf("Compact on a cancelled context = (%d, %d, %v), want (%d, %d, context.Canceled)", before, after, err, len(orig), len(orig))
	}
	if !reflect.DeepEqual(e.Messages, orig) {
		t.Fatalf("cancelled manual compaction changed the history:\n%+v", e.Messages)
	}
}

func TestSharedHistoryGuards(t *testing.T) {
	isolateAgentTest(t)
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(t.TempDir(), "model-a", "shared")
	if err != nil {
		t.Fatal(err)
	}
	orig := prunableHistory(5000)
	rev, err := st.ReplaceMessages(meta.ID, orig, meta.Revision)
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeServer(t)
	e := &Engine{
		Store: st, SessionID: meta.ID, StoreRevision: rev,
		Messages: cloneMessages(orig), ReadOnlyHistory: true,
		AutoCompactChars: 6000, Client: fs.client(), Model: "model-a",
	}
	checkHistory := func(want []model.Message, wantRev int64) {
		t.Helper()
		disk, diskRev, err := st.LoadMessagesWithRevision(meta.ID)
		if err != nil || diskRev != wantRev || !reflect.DeepEqual(disk, want) {
			t.Fatalf("unexpected disk history: revision %d, messages %d, err %v", diskRev, len(disk), err)
		}
		if e.StoreRevision != rev || !reflect.DeepEqual(e.Messages, orig) {
			t.Fatal("rejected operation changed engine history")
		}
	}
	if _, _, err := e.Compact(t.Context()); !errors.Is(err, ErrReadOnlySession) {
		t.Fatalf("read-only compact: %v", err)
	}
	e.maybeAutoCompact(t.Context())
	if _, err := e.RunTurn(t.Context(), "blocked", Hooks{}); !errors.Is(err, ErrReadOnlySession) {
		t.Fatalf("read-only turn: %v", err)
	}
	if err := e.appendMessage(model.Message{Role: "user"}); !errors.Is(err, ErrReadOnlySession) {
		t.Fatalf("read-only append: %v", err)
	}
	if err := e.commitCompacted(nil, true); !errors.Is(err, ErrReadOnlySession) {
		t.Fatalf("read-only best-effort compact: %v", err)
	}
	if fs.callCount() != 0 {
		t.Fatal("read-only history triggered a model request")
	}
	checkHistory(orig, rev)

	e.ReadOnlyHistory = false
	e.SetClient(nil)
	newer := model.Message{Role: "user", Content: "concurrent append"}
	if err := st.AppendMessage(meta.ID, newer); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Compact(t.Context()); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale compact: %v", err)
	}
	checkHistory(append(orig, newer), rev+1)
	if _, _, err := e.compact(t.Context(), compactOptions{auto: true, charLimit: 6000}); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale auto-prune: %v", err)
	}
	checkHistory(append(orig, newer), rev+1)
}

func TestManualCompactDoesNotPrune(t *testing.T) {
	isolateAgentTest(t)

	orig := prunableHistory(5000)
	ws := t.TempDir()
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatalf("store.OpenDir: %v", err)
	}
	meta, err := st.Create(ws, "mock-model", "manual")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	})
	e := &Engine{Client: fs.client(), Model: "mock-model", Store: st, SessionID: meta.ID, StoreRevision: meta.Revision, Messages: cloneMessages(orig), AutoCompactChars: 6000}
	before, after, err := e.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if before != 13 || after != 5 {
		t.Fatalf("before=%d after=%d, want 13/5", before, after)
	}
	if e.Messages[0].Role != "system" || !strings.Contains(e.Messages[0].Content, "compacted") {
		t.Errorf("expected a deterministic summary, got %+v", e.Messages[0])
	}
	if !reflect.DeepEqual(e.Messages[1:], orig[9:]) {
		t.Errorf("recent messages = %+v, want %+v", e.Messages[1:], orig[9:])
	}
	loaded, err := st.LoadMessages(meta.ID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if !reflect.DeepEqual(loaded, e.Messages) {
		t.Errorf("stored history differs from memory:\nstored=%+v\nmemory=%+v", loaded, e.Messages)
	}
}

func TestTranscriptAndDeterministicSummaryKeepHeadAndTail(t *testing.T) {
	isolateAgentTest(t)

	// U+00B5 appears nowhere else in the summarizer request, so counting it
	// proves exactly the head and tail runes were sent.
	body := "BEGIN" + strings.Repeat("µ", transcriptLineChars+200) + "END"
	line := messageLine(model.Message{Role: "tool", Content: body})
	loc := trimmedMarkerPattern.FindStringSubmatchIndex(line)
	if loc == nil {
		t.Fatalf("message line has no trim marker: %q", line)
	}
	head, tail := line[:loc[0]], line[loc[1]:]
	trimmed, _ := strconv.Atoi(line[loc[2]:loc[3]])
	if trimmed != utf8.RuneCountInString(body)-utf8.RuneCountInString(head)-utf8.RuneCountInString(tail) {
		t.Errorf("trimmed = %d, want %d", trimmed, utf8.RuneCountInString(body)-utf8.RuneCountInString(head)-utf8.RuneCountInString(tail))
	}
	if !strings.HasPrefix(head, "BEGIN") || !strings.HasSuffix(tail, "END") {
		t.Errorf("line lost its ends: %q … %q", head, tail)
	}
	kept := strings.Count(head, "µ") + strings.Count(tail, "µ")
	if utf8.RuneCountInString(line) != transcriptLineChars {
		t.Errorf("line = %d runes, want %d", utf8.RuneCountInString(line), transcriptLineChars)
	}

	msgs := []model.Message{
		{Role: "tool", ToolCallID: "r1", Name: "read_file", Content: body},
		{Role: "user", Content: "short"},
	}
	transcript := formatTranscript(msgs)
	if !strings.HasPrefix(transcript, "tool: BEGIN") || !strings.Contains(transcript, "END\nuser: short") {
		t.Errorf("transcript does not keep head and tail:\n%s", transcript)
	}
	summary := deterministicSummary(msgs)
	if !strings.HasPrefix(summary, "[Conversation summary: 2 earlier messages compacted]\n- tool: BEGIN") || !strings.Contains(summary, "END\n- user: short") {
		t.Errorf("deterministic summary does not keep head and tail:\n%s", summary)
	}

	// Short lines are untouched and the summarizer only sees the bounded transcript.
	short := messageLine(model.Message{Role: "user", Content: "  keep\n\tspacing  "})
	if short != "keep spacing" {
		t.Errorf("short line = %q, want %q", short, "keep spacing")
	}
	fs := newFakeServer(t, respondChat("summary", "", nil, model.Usage{}))
	e := &Engine{Client: fs.client(), Model: "mock-model", Messages: append(cloneMessages(msgs), makeMessages(6)...), AutoCompactChars: 10}
	e.maybeAutoCompact(context.Background())
	sent := string(fs.requestBody(0))
	if fs.callCount() != 1 || !strings.Contains(sent, "BEGIN") || !strings.Contains(sent, "END\\nuser: short") {
		t.Fatalf("summarizer request lacks the excerpt (calls = %d):\n%s", fs.callCount(), sent)
	}
	if got := strings.Count(sent, "µ"); got != kept {
		t.Errorf("summarizer request carries %d body runes, want the %d kept head and tail runes", got, kept)
	}
}

type oversizedOutputTool struct {
	output string
}

func (o *oversizedOutputTool) Name() string                       { return "big_output" }
func (o *oversizedOutputTool) Description() string                { return "Returns oversized output" }
func (o *oversizedOutputTool) Capability() permissions.Capability { return permissions.CapRead }
func (o *oversizedOutputTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (o *oversizedOutputTool) Execute(context.Context, json.RawMessage, *tools.Env) (string, error) {
	return o.output, nil
}

func TestRunTurnTrimsOversizedToolOutputHeadTail(t *testing.T) {
	isolateAgentTest(t)

	ws := t.TempDir()
	raw := "PREFIX-START-" + strings.Repeat("Z", DefaultMaxToolOutputChars+4000) + "-END-SUFFIX"
	reg := tools.NewRegistry()
	reg.Register(&oversizedOutputTool{output: raw})

	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{makeToolCall("big_1", "big_output", `{}`)}, model.Usage{}),
		respondChat("inspected head and tail", "", nil, model.Usage{}),
	)
	e := &Engine{
		Client:    fs.client(),
		Registry:  reg,
		Model:     "mock-model",
		Workspace: ws,
	}

	res, err := e.RunTurn(context.Background(), "run big tool", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Response != "inspected head and tail" {
		t.Fatalf("Response = %q", res.Response)
	}
	toolMsg := e.Messages[2].Content
	if utf8.RuneCountInString(toolMsg) > DefaultMaxToolOutputChars {
		t.Fatalf("tool output exceeds DefaultMaxToolOutputChars: %d", utf8.RuneCountInString(toolMsg))
	}
	for _, want := range []string{"PREFIX-START-", "[trimmed ", "-END-SUFFIX"} {
		if !strings.Contains(toolMsg, want) {
			t.Errorf("trimmed tool output missing %q", want)
		}
	}
	if !strings.Contains(string(fs.requestBody(1)), "-END-SUFFIX") {
		t.Errorf("second request did not receive preserved tail")
	}
}

func TestRunTurnContinuesWhenAutoCompactSummarizerFails(t *testing.T) {
	isolateAgentTest(t)

	orig := prunableHistory(5000)
	ws := t.TempDir()
	st, err := store.OpenDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Create(ws, "mock-model", "auto-compact-fallback")
	if err != nil {
		t.Fatal(err)
	}
	rev, err := st.ReplaceMessages(meta.ID, orig, meta.Revision)
	if err != nil {
		t.Fatal(err)
	}

	fs := newFakeServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			http.Error(w, "summarizer 500", http.StatusInternalServerError)
		},
		respondChat("Completed despite summarizer 500.", "", nil, model.Usage{}),
	)

	e := &Engine{
		Client:            fs.client(),
		Model:             "mock-model",
		Store:             st,
		SessionID:         meta.ID,
		StoreRevision:     rev,
		Messages:          cloneMessages(orig),
		AutoCompactTokens: 1500,
	}

	res, err := e.RunTurn(context.Background(), "keep going", Hooks{})
	if err != nil {
		t.Fatalf("RunTurn aborted on summarizer failure: %v", err)
	}
	if res.Response != "Completed despite summarizer 500." {
		t.Fatalf("Response = %q", res.Response)
	}
	if fs.callCount() != 2 {
		t.Fatalf("callCount = %d, want 2 (1 failed compact + 1 turn)", fs.callCount())
	}
	if !strings.HasPrefix(e.Messages[2].Content, "[pruned earlier tool output") {
		t.Errorf("oldest tool output was not pruned: %q", e.Messages[2].Content)
	}
	if e.Messages[8].Content != orig[8].Content {
		t.Errorf("recent tool output c was altered when budget already recovered")
	}
	if e.Messages[len(e.Messages)-2].Content != "keep going" {
		t.Errorf("user message missing from history: %+v", e.Messages[len(e.Messages)-2])
	}
}

func TestTrimBytesHeadTailAndPrepareCompactOlder(t *testing.T) {
	isolateAgentTest(t)

	t.Run("trimBytesHeadTail respects byte limit and valid UTF-8", func(t *testing.T) {
		for _, maxBytes := range []int{-5, 0, 1, 2, 3, 4, 25, 28, 31, 64, 256, 512} {
			for _, input := range []string{
				"",
				"short",
				strings.Repeat("a", 1024),
				"HEAD-" + strings.Repeat("漢", 400) + "-TAIL",
				"HEAD-" + strings.Repeat("😀", 300) + "-TAIL",
				"mix-" + strings.Repeat("µ漢😀a", 200) + "-end",
			} {
				got := trimBytesHeadTail(input, maxBytes)
				if maxBytes <= 0 {
					if got != "" {
						t.Fatalf("trimBytesHeadTail(..., %d) = %q, want empty", maxBytes, got)
					}
					continue
				}
				if len(got) > maxBytes {
					t.Fatalf("limit %d: len(out) = %d > %d", maxBytes, len(got), maxBytes)
				}
				if !utf8.ValidString(got) {
					t.Fatalf("limit %d: invalid UTF-8 output %q", maxBytes, got)
				}
				if len(input) <= maxBytes && got != input {
					t.Fatalf("limit %d: short input changed from %q to %q", maxBytes, input, got)
				}
			}
		}
	})

	t.Run("prepareCompactOlder shrinks bulky payloads without mutating history", func(t *testing.T) {
		hugeASCIITool := "ASCII_HEAD:" + strings.Repeat("A", 50*1024) + ":ASCII_TAIL"
		hugeCJKTool := "CJK_HEAD:" + strings.Repeat("漢", 20*1024) + ":CJK_TAIL"
		hugeArgsASCII := `{"path":"big.txt","payload":"` + strings.Repeat("X", 10*1024) + `"}`
		hugeArgsCJK := `{"query":"` + strings.Repeat("龍", 4*1024) + `"}`
		hugeImageURL := "data:image/png;base64," + strings.Repeat("B", 16*1024)

		orig := []model.Message{
			{
				Role:             "user",
				Content:          "inspect files and images",
				ReasoningContent: strings.Repeat("R", 4096),
				LyonThinking:     strings.Repeat("T", 4096),
				LyonElapsedMS:    1234,
				ContentParts: []model.ContentPart{
					{Type: "text", Text: "look at this"},
					{Type: "image_url", ImageURL: &model.ImageURL{URL: hugeImageURL, Detail: "high"}},
				},
			},
			{
				Role:             "assistant",
				ReasoningContent: "secret chain of thought",
				LyonThinking:     "local thinking",
				LyonElapsedMS:    999,
				ToolCalls: []model.ToolCall{
					makeToolCall("c1", "write_file", hugeArgsASCII),
					makeToolCall("c2", "search_cjk", hugeArgsCJK),
				},
			},
			{Role: "tool", ToolCallID: "c1", Name: "write_file", Content: hugeASCIITool},
			{Role: "tool", ToolCallID: "c2", Name: "search_cjk", Content: hugeCJKTool},
		}

		// Snapshot original fields to assert non-mutation.
		origTool0 := orig[2].Content
		origTool1 := orig[3].Content
		origArg0 := orig[1].ToolCalls[0].Function.Arguments
		origArg1 := orig[1].ToolCalls[1].Function.Arguments
		origReasoning := orig[0].ReasoningContent
		origThinking := orig[0].LyonThinking
		origImageURL := orig[0].ContentParts[1].ImageURL.URL

		prepared := prepareCompactOlder(orig)
		if len(prepared) != len(orig) {
			t.Fatalf("prepared len = %d, want %d", len(prepared), len(orig))
		}

		// Original messages and nested slices must stay completely untouched.
		if orig[2].Content != origTool0 || orig[3].Content != origTool1 ||
			orig[1].ToolCalls[0].Function.Arguments != origArg0 ||
			orig[1].ToolCalls[1].Function.Arguments != origArg1 ||
			orig[0].ReasoningContent != origReasoning ||
			orig[0].LyonThinking != origThinking ||
			orig[0].ContentParts[1].ImageURL == nil ||
			orig[0].ContentParts[1].ImageURL.URL != origImageURL {
			t.Fatal("prepareCompactOlder mutated caller message slice")
		}

		// Prepared tool outputs bounded strictly <= 512 bytes and valid UTF-8.
		for _, idx := range []int{2, 3} {
			got := prepared[idx].Content
			if len(got) > compactToolOutputMaxBytes {
				t.Errorf("prepared[%d].Content len = %d, want <= %d", idx, len(got), compactToolOutputMaxBytes)
			}
			if !utf8.ValidString(got) {
				t.Errorf("prepared[%d].Content is not valid UTF-8", idx)
			}
		}

		// Prepared tool call arguments bounded strictly <= 256 bytes and valid UTF-8.
		for j, tc := range prepared[1].ToolCalls {
			if len(tc.Function.Arguments) > compactToolCallArgsMaxBytes {
				t.Errorf("prepared[1].ToolCalls[%d].Arguments len = %d, want <= %d", j, len(tc.Function.Arguments), compactToolCallArgsMaxBytes)
			}
			if !utf8.ValidString(tc.Function.Arguments) {
				t.Errorf("prepared[1].ToolCalls[%d].Arguments is not valid UTF-8", j)
			}
		}

		// Heavy local/multimodal fields stripped cleanly.
		for i, m := range prepared {
			if m.ReasoningContent != "" || m.LyonThinking != "" || m.LyonElapsedMS != 0 {
				t.Errorf("prepared[%d] retained reasoning/thinking bloat: %+v", i, m)
			}
		}
		if len(prepared[0].ContentParts) != 2 || prepared[0].ContentParts[1].ImageURL != nil ||
			prepared[0].ContentParts[1].Type != "text" || prepared[0].ContentParts[1].Text != "[image]" {
			t.Errorf("image part not replaced cleanly: %+v", prepared[0].ContentParts)
		}

		// Rendered transcript keeps CJK tool output <= 512 bytes rather than inflating via 200-rune limit.
		cjkLine := messageLine(prepared[3])
		if len(cjkLine) > compactToolOutputMaxBytes || !utf8.ValidString(cjkLine) {
			t.Errorf("rendered CJK tool line len = %d (valid=%t), want <= %d", len(cjkLine), utf8.ValidString(cjkLine), compactToolOutputMaxBytes)
		}
		directCJKLine := messageLine(model.Message{Role: "tool", Content: hugeCJKTool})
		if len(directCJKLine) > compactToolOutputMaxBytes || !utf8.ValidString(directCJKLine) {
			t.Errorf("direct messageLine on CJK tool output len = %d (valid=%t), want <= %d", len(directCJKLine), utf8.ValidString(directCJKLine), compactToolOutputMaxBytes)
		}
	})

	t.Run("compaction request shrinks older payloads and keeps recent memory intact", func(t *testing.T) {
		hugeOlderTool := "OLD_HEAD:" + strings.Repeat("漢", 20*1024) + ":OLD_TAIL"
		hugeOlderArgs := `{"data":"` + strings.Repeat("龍", 4*1024) + `"}`
		hugeRecentTool := "RECENT_HEAD:" + strings.Repeat("Z", 50*1024) + ":RECENT_TAIL"

		orig := []model.Message{
			{Role: "user", Content: "step 1"},
			{Role: "assistant", ToolCalls: []model.ToolCall{makeToolCall("old_1", "big_tool", hugeOlderArgs)}},
			{Role: "tool", ToolCallID: "old_1", Name: "big_tool", Content: hugeOlderTool},
			{Role: "user", Content: "step 2"},
			{Role: "assistant", Content: "ack"},
			{Role: "assistant", ToolCalls: []model.ToolCall{makeToolCall("rec_1", "read_file", `{"path":"recent.txt"}`)}},
			{Role: "tool", ToolCallID: "rec_1", Name: "read_file", Content: hugeRecentTool},
			{Role: "user", Content: "recent q"},
			{Role: "assistant", Content: "recent a"},
		}
		split := splitRecentIndex(orig)
		if split != 5 {
			t.Fatalf("splitRecentIndex = %d, want 5", split)
		}

		fs := newFakeServer(t, respondChat("- compacted bullets", "", nil, model.Usage{}))
		e := &Engine{
			Client:   fs.client(),
			Model:    "mock-model",
			Messages: cloneMessages(orig),
		}
		before, after, err := e.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if before != len(orig) || after != 1+(len(orig)-split) {
			t.Fatalf("before=%d after=%d, want %d/%d", before, after, len(orig), 1+(len(orig)-split))
		}
		if fs.callCount() != 1 {
			t.Fatalf("calls = %d, want 1", fs.callCount())
		}

		rawBody := fs.requestBody(0)
		if !utf8.Valid(rawBody) {
			t.Fatal("compaction request body is not valid UTF-8")
		}
		body := decodeRequest(t, rawBody)
		msgs, ok := body["messages"].([]any)
		if !ok || len(msgs) != 2 {
			t.Fatalf("unexpected summarizer messages: %#v", body["messages"])
		}
		sysMsg := msgs[0].(map[string]any)["content"].(string)
		if !strings.HasPrefix(sysMsg, "Summarize the earlier conversation faithfully") || !strings.Contains(sysMsg, "<= 800 words") {
			t.Errorf("unexpected compaction system prompt: %q", sysMsg)
		}
		userMsg := msgs[1].(map[string]any)["content"].(string)
		if strings.Contains(userMsg, strings.Repeat("龍", 20)) {
			t.Errorf("compaction request leaked huge 10KiB tool_calls arguments")
		}
		for _, line := range strings.Split(userMsg, "\n") {
			if strings.HasPrefix(line, "tool: ") {
				payload := strings.TrimPrefix(line, "tool: ")
				if len(payload) > compactToolOutputMaxBytes {
					t.Errorf("summarizer tool line payload = %d bytes, want <= %d", len(payload), compactToolOutputMaxBytes)
				}
			}
		}

		// Recent bulky message in e.Messages must remain untouched in memory.
		if e.Messages[2].Content != hugeRecentTool {
			t.Errorf("recent tool output in memory was altered (len=%d, want=%d)", len(e.Messages[2].Content), len(hugeRecentTool))
		}
		if !reflect.DeepEqual(e.Messages[1:], orig[split:]) {
			t.Errorf("recent messages altered after compaction")
		}
	})
}

func TestCompactionPromptAndResponsesPromptCacheKey(t *testing.T) {
	isolateAgentTest(t)

	fs := newFakeServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"- bullet summary\"}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":2,\"total_tokens\":6}}}\n\n")
	})
	client := fs.client()
	client.API = "responses"

	e := &Engine{
		Client:    client,
		Model:     "gpt-5.2",
		SessionID: "sess-compact-cache",
		Messages:  makeMessages(8),
	}
	before, after, err := e.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if before != 8 || after != 5 || e.Messages[0].Content != "- bullet summary" {
		t.Fatalf("unexpected compaction result: before=%d after=%d summary=%q", before, after, e.Messages[0].Content)
	}
	if fs.callCount() != 1 {
		t.Fatalf("calls = %d, want 1", fs.callCount())
	}
	body := decodeRequest(t, fs.requestBody(0))
	if got := body["prompt_cache_key"]; got != "lyon-business:sess-compact-cache" {
		t.Errorf("prompt_cache_key = %#v, want %q", got, "lyon-business:sess-compact-cache")
	}
	instructions, _ := body["instructions"].(string)
	if !strings.HasPrefix(instructions, "Summarize the earlier conversation faithfully") ||
		!strings.Contains(instructions, "bullet points (<= 800 words)") {
		t.Errorf("instructions = %q", instructions)
	}
}

func TestCompactTimeoutFastFallback(t *testing.T) {
	isolateAgentTest(t)

	if DefaultCompactTimeout != 120*time.Second {
		t.Fatalf("DefaultCompactTimeout = %v, want 120s", DefaultCompactTimeout)
	}
	if got := (&Engine{}).compactTimeout(); got != 120*time.Second {
		t.Fatalf("default compactTimeout() = %v, want 120s", got)
	}
	if got := (&Engine{CompactTimeout: -5 * time.Second}).compactTimeout(); got != 120*time.Second {
		t.Fatalf("negative compactTimeout() = %v, want 120s", got)
	}
	if got := (&Engine{CompactTimeout: 50 * time.Millisecond}).compactTimeout(); got != 50*time.Millisecond {
		t.Fatalf("configured compactTimeout() = %v, want 50ms", got)
	}

	hangingHandler := func(_ http.ResponseWriter, r *http.Request, _ []byte) {
		<-r.Context().Done()
	}

	t.Run("maybeAutoCompact and RunTurn fall back rapidly on hanging summarizer", func(t *testing.T) {
		orig := prunableHistory(5000)
		fs := newFakeServer(t,
			hangingHandler,
			respondChat("Turn succeeded after timeout fallback.", "", nil, model.Usage{}),
		)
		// Enable default retry budget (6) to prove timeout + CloneWithMaxRetries does not stall.
		client := fs.client()
		client.MaxRetries = model.DefaultMaxRetries
		client.RetryBaseDelay = 200 * time.Millisecond

		e := &Engine{
			Client:            client,
			Model:             "mock-model",
			Messages:          cloneMessages(orig),
			AutoCompactTokens: 1500,
			CompactTimeout:    50 * time.Millisecond,
		}
		start := time.Now()
		res, err := e.RunTurn(context.Background(), "continue", Hooks{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("RunTurn failed on summarizer timeout: %v", err)
		}
		if res.Response != "Turn succeeded after timeout fallback." {
			t.Fatalf("Response = %q", res.Response)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("RunTurn with timed-out summarizer took %v, want < 500ms", elapsed)
		}
		if fs.callCount() != 2 {
			t.Fatalf("callCount = %d, want 2 (1 timed-out compact + 1 turn)", fs.callCount())
		}
		if !strings.HasPrefix(e.Messages[2].Content, "[pruned earlier tool output") {
			t.Errorf("oldest tool output was not pruned after timeout: %q", e.Messages[2].Content)
		}
	})

	t.Run("maybeAutoCompact falls back to deterministic summary when pruning insufficient", func(t *testing.T) {
		orig := prunableHistory(5000)
		fs := newFakeServer(t, hangingHandler)
		e := &Engine{
			Client:           fs.client(),
			Model:            "mock-model",
			Messages:         cloneMessages(orig),
			AutoCompactChars: 10,
			CompactTimeout:   50 * time.Millisecond,
		}
		start := time.Now()
		e.maybeAutoCompact(context.Background())
		elapsed := time.Since(start)
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("maybeAutoCompact took %v, want < 500ms", elapsed)
		}
		if len(e.Messages) != 5 || e.Messages[0].Role != "system" || !strings.Contains(e.Messages[0].Content, "compacted") {
			t.Fatalf("expected deterministic fallback after timeout, got %+v", e.Messages)
		}
	})

	t.Run("manual Compact falls back rapidly to deterministic summary", func(t *testing.T) {
		orig := prunableHistory(5000)
		fs := newFakeServer(t, hangingHandler)
		client := fs.client()
		client.MaxRetries = model.DefaultMaxRetries

		e := &Engine{
			Client:         client,
			Model:          "mock-model",
			Messages:       cloneMessages(orig),
			CompactTimeout: 50 * time.Millisecond,
		}
		start := time.Now()
		before, after, err := e.Compact(context.Background())
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Compact failed on summarizer timeout: %v", err)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("Compact took %v, want < 500ms", elapsed)
		}
		if before != 13 || after != 5 || e.Messages[0].Role != "system" || !strings.Contains(e.Messages[0].Content, "compacted") {
			t.Fatalf("unexpected fallback result: before=%d after=%d summary=%+v", before, after, e.Messages[0])
		}
		if fs.callCount() != 1 {
			t.Fatalf("callCount = %d, want 1", fs.callCount())
		}
	})

	t.Run("transient 503 retries at most once on summarizer", func(t *testing.T) {
		fs := newFakeServer(t,
			func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				http.Error(w, "busy", http.StatusServiceUnavailable)
			},
			func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				http.Error(w, "still busy", http.StatusServiceUnavailable)
			},
		)
		client := fs.client()
		client.MaxRetries = model.DefaultMaxRetries
		client.RetryBaseDelay = time.Millisecond

		e := &Engine{
			Client:   client,
			Model:    "mock-model",
			Messages: makeMessages(8),
		}
		before, after, err := e.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if before != 8 || after != 5 || !strings.Contains(e.Messages[0].Content, "compacted") {
			t.Fatalf("unexpected fallback result: before=%d after=%d msg=%+v", before, after, e.Messages[0])
		}
		if fs.callCount() != 2 {
			t.Fatalf("callCount = %d, want 2 (1 initial + 1 capped retry)", fs.callCount())
		}
		if client.MaxRetries != model.DefaultMaxRetries {
			t.Errorf("original client MaxRetries mutated to %d", client.MaxRetries)
		}
	})
}

func TestSummaryTranscriptBudget(t *testing.T) {
	msgs := []model.Message{{Role: "system", Content: "previous summary", CompactFacts: &model.CompactFacts{Files: []string{"ledger.go"}}}, {Role: "user", Content: "original goal"}}
	for range 200 {
		msgs = append(msgs, model.Message{Role: "tool", Content: strings.Repeat("界", 4000)})
	}
	msgs = append(msgs, model.Message{Role: "assistant", Content: "most recent"})
	got := formatTranscript(prepareCompactOlder(msgs))
	if len(got) > 128*1024 || !utf8.ValidString(got) {
		t.Fatalf("invalid transcript: %d bytes", len(got))
	}
	for _, want := range []string{"previous summary", "ledger.go", "original goal", "most recent"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestCompactOllamaLiveWindow(t *testing.T) {
	size := 8192
	c := model.NewClient("http://localhost:11434", "", "ollama", "en")
	if err := c.Configure(model.Options{NumCtx: &size}); err != nil {
		t.Fatal(err)
	}
	e := &Engine{Client: c, Model: "qwen3"}
	if chars, tokens := e.autoCompactLimits(); tokens != 6144 || chars != 24576 {
		t.Fatalf("%d / %d", chars, tokens)
	}
	e.SetClient(model.NewClient("https://example.org", "", "chat", "en"))
	e.SetModel("gpt-5")
	if e.ContextWindow() != 400000 || e.DefaultTokenBudget() != DefaultAutoCompactTokens {
		t.Fatal("stale context limits")
	}
}
