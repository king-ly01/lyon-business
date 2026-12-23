package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/hooks"
	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/store"
	"github.com/king-ly01/lyon-business/internal/tools"
)

const (
	compactRecentMessages = 4

	// DefaultAutoCompactTokens is the estimated prompt-token budget that
	// applies together with DefaultAutoCompactChars when neither
	// AutoCompactChars nor AutoCompactTokens holds a positive value; a history
	// compacts once it exceeds either budget. It is a quarter of the character
	// default, matching the ASCII token estimate, so dense CJK scripts reach
	// the token budget first.
	DefaultAutoCompactTokens = 65_536

	// DefaultMaxToolOutputChars bounds the runes kept from a single tool output.
	DefaultMaxToolOutputChars = 24_000

	// DefaultAutoCompactChars is the character budget, counted in bytes, that
	// applies together with DefaultAutoCompactTokens when neither
	// AutoCompactChars nor AutoCompactTokens holds a positive value; a history
	// compacts once it exceeds either budget.
	DefaultAutoCompactChars = 262_144

	// transcriptLineChars bounds each message line of a summarizer transcript
	// and of the deterministic summary.
	transcriptLineChars = 4000

	// prunedToolBodyChars is the head/tail excerpt kept when an earlier tool
	// body is pruned after a summarizer failure.
	prunedToolBodyChars = 200

	compactToolOutputMaxBytes   = 8192
	compactToolCallArgsMaxBytes = 1024

	// DefaultCompactTimeout bounds each model-based compaction request before
	// falling back to local pruning or deterministic summarization.
	DefaultCompactTimeout = 120 * time.Second
)

// TrimHeadTail bounds s to at most maxChars runes while keeping the beginning
// and the end of the text. Dropped runes are replaced by one marker of the form
// "\n...[trimmed N chars]...\n" whose N is the exact number of runes removed.
// When the marker cannot fit, the leading maxChars runes are returned instead.
func TrimHeadTail(s string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	total := utf8.RuneCountInString(s)
	if total <= maxChars {
		return s
	}
	// The marker width grows with the digit count of the trimmed total, so
	// settle on a count whose own marker leaves exactly that many runes out.
	keep := maxChars
	var marker string
	for {
		marker = fmt.Sprintf("\n...[trimmed %d chars]...\n", total-keep)
		if keep+len(marker) == maxChars {
			break
		}
		keep = maxChars - len(marker)
		if keep < 0 {
			return string([]rune(s)[:maxChars])
		}
	}
	head, tail := 0, len(s)
	for range keep / 2 {
		_, size := utf8.DecodeRuneInString(s[head:])
		head += size
	}
	for range keep - keep/2 {
		_, size := utf8.DecodeLastRuneInString(s[:tail])
		tail -= size
	}
	return s[:head] + marker + s[tail:]
}

// trimBytesHeadTail bounds s to at most maxBytes bytes while keeping valid
// UTF-8 rune boundaries at the beginning and end of the text.
func trimBytesHeadTail(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	if len(s) <= maxBytes {
		return s
	}
	keepBudget := maxBytes
	for {
		headEnd := utf8PrefixBound(s, keepBudget/2)
		tailStart := utf8SuffixBound(s, keepBudget-keepBudget/2)
		if tailStart < headEnd {
			tailStart = headEnd
		}
		kept := headEnd + (len(s) - tailStart)
		marker := fmt.Sprintf("\n...[truncated %d bytes]...\n", len(s)-kept)
		if kept+len(marker) <= maxBytes {
			return s[:headEnd] + marker + s[tailStart:]
		}
		keepBudget = maxBytes - len(marker)
		if keepBudget < 0 {
			return s[:utf8PrefixBound(s, maxBytes)]
		}
	}
}

func utf8PrefixBound(s string, maxBytes int) int {
	if maxBytes <= 0 {
		return 0
	}
	if maxBytes >= len(s) {
		return len(s)
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

func utf8SuffixBound(s string, maxBytes int) int {
	if maxBytes <= 0 {
		return len(s)
	}
	if maxBytes >= len(s) {
		return 0
	}
	i := len(s) - maxBytes
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

// EstimateTokens approximates the prompt tokens needed for msgs: each rune in
// the Han, Hiragana, Katakana and Hangul scripts counts as one token, every
// other rune as a quarter of a token, plus four tokens of framing per message
// and 1000 tokens per image.
func EstimateTokens(msgs []model.Message) int {
	total := 0
	for _, m := range msgs {
		total += messageTokenQuarters(m)
	}
	return (total + 2) / 4
}

func textTokenQuarters(s string) int {
	total := 0
	for _, r := range s {
		if denseTokenRune(r) {
			total += 4
		} else {
			total++
		}
	}
	return total
}

func denseTokenRune(r rune) bool {
	return r > 0x7F && (unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r))
}

func messageTokenQuarters(m model.Message) int {
	total := 4*4 + textTokenQuarters(m.Content) + textTokenQuarters(m.ReasoningContent)
	for _, tc := range m.ToolCalls {
		total += textTokenQuarters(tc.Function.Name) + textTokenQuarters(tc.Function.Arguments)
	}
	for _, cp := range m.ContentParts {
		total += textTokenQuarters(cp.Text)
		if cp.ImageURL != nil {
			total += 4 * 1000
		}
	}
	return total
}

func messageChars(m model.Message) int {
	total := len(m.Content) + len(m.ReasoningContent)
	for _, tc := range m.ToolCalls {
		total += len(tc.Function.Name) + len(tc.Function.Arguments)
	}
	for _, cp := range m.ContentParts {
		total += len(cp.Text)
		if cp.ImageURL != nil {
			total += 4000
		}
	}
	return total
}

func estimateMessageChars(msgs []model.Message) int {
	total := 0
	for _, m := range msgs {
		total += messageChars(m)
	}
	return total
}

// autoCompactLimits returns the character and token budgets for automatic
// compaction; a zero budget is disabled. When neither budget is configured
// with a positive value both defaults apply together, so the history compacts
// once it exceeds either DefaultAutoCompactChars bytes or
// DefaultAutoCompactTokens estimated tokens.
func (e *Engine) autoCompactLimits() (charLimit int, tokenLimit int) {
	if e.CompactBytesOverride > 0 {
		return e.CompactBytesOverride, 0
	}
	charLimit = max(e.AutoCompactChars, 0)
	tokenLimit = max(e.AutoCompactTokens, 0)
	if charLimit == 0 && tokenLimit == 0 {
		charLimit = DefaultAutoCompactChars
		tokenLimit = DefaultAutoCompactTokens
	}
	return charLimit, tokenLimit
}

func withinAutoCompactBudget(chars, tokens, charLimit, tokenLimit int) bool {
	if charLimit > 0 && chars > charLimit {
		return false
	}
	if tokenLimit > 0 && tokens > tokenLimit {
		return false
	}
	return true
}

func overBudget(msgs []model.Message, charLimit, tokenLimit int) bool {
	return charLimit > 0 && estimateMessageChars(msgs) > charLimit ||
		tokenLimit > 0 && EstimateTokens(msgs) > tokenLimit
}

// maybeAutoCompact compacts the history in place once it exceeds the character
// or token budget. The model summary is tried first; when the summarizer fails
// or returns nothing, the oldest bulky tool bodies are pruned until the history
// fits again, and only a deterministic summary is used when pruning cannot get
// there. Persistence is best effort and everything stops on cancellation.
func (e *Engine) maybeAutoCompact(ctx context.Context) {
	if e.ReadOnlyHistory || ctx.Err() != nil || len(e.Messages) <= 6 {
		return
	}
	charLimit, tokenLimit := e.autoCompactLimits()
	if !overBudget(e.Messages, charLimit, tokenLimit) {
		return
	}
	_, _, _ = e.compact(ctx, compactOptions{auto: true, charLimit: charLimit, tokenLimit: tokenLimit})
}

// compactOptions selects the automatic behaviour and carries the resolved
// budgets that pruning has to satisfy.
type compactOptions struct {
	auto       bool
	charLimit  int
	tokenLimit int
}

// Compact summarizes older messages and keeps the most recent messages intact.
// It is the manual entry point: the model summary is tried first, a
// deterministic summary is used when the model is unavailable or fails, and a
// persistence error leaves the in-memory history untouched.
func (e *Engine) Compact(ctx context.Context) (beforeCount int, afterCount int, err error) {
	return e.compact(ctx, compactOptions{})
}

func (e *Engine) compact(ctx context.Context, opts compactOptions) (beforeCount int, afterCount int, err error) {
	beforeCount = len(e.Messages)
	if e.ReadOnlyHistory {
		return beforeCount, beforeCount, ErrReadOnlySession
	}
	if opts.auto && beforeCount <= 6 {
		return beforeCount, beforeCount, nil
	}
	if !opts.auto && beforeCount <= 1 {
		return beforeCount, beforeCount, nil
	}

	if e.HooksManager != nil {
		_, _ = e.HooksManager.RunLifecycle(ctx, hooks.EventPreCompact, map[string]any{
			"session_id":    e.SessionID,
			"message_count": beforeCount,
			"auto":          opts.auto,
		}, e.Workspace, false)
	}

	split := splitRecentIndex(e.Messages)
	if split <= 0 {
		if beforeCount > 2 {
			// The fallback keeps the same group rule as the main split: an
			// assistant's calls, and the signed blocks riding on them, stay
			// with their results.
			split = keepFrom(e.Messages, beforeCount-2)
		} else {
			split = beforeCount
		}
	}
	older := e.Messages[:split]

	summary := ""
	if e.CurrentClient() != nil && strings.TrimSpace(e.CurrentModel()) != "" {
		summary = e.summarizeWithModel(ctx, older)
	}
	if err := ctx.Err(); err != nil {
		return beforeCount, beforeCount, err
	}
	if strings.TrimSpace(summary) != "" {
		compacted := withSummary(summary, e.Messages[split:])
		compacted[0].CompactFacts = e.compactFacts(older)
		if err := e.commitCompacted(compacted, opts.auto); err != nil {
			return beforeCount, beforeCount, err
		}
		return beforeCount, len(compacted), nil
	}

	// The facts come from the unpruned history: a pruned body no longer
	// starts with "Error:" and its anchor line is gone.
	facts := e.compactFacts(e.Messages)
	// An explicit byte override requires a structured fallback even if pruning would fit.
	if opts.auto && e.CompactBytesOverride == 0 {
		base, baseSplit := e.Messages, split
		if hasCompactFacts(facts) {
			// The refreshed summary is in place before pruning so its size
			// is part of the budget the pruned history has to satisfy.
			base, baseSplit = withPrunedFacts(e.Messages, split, facts)
		}
		if pruned, ok := pruneEarlierToolOutputs(base, baseSplit, opts.charLimit, opts.tokenLimit); ok {
			if err := e.commitCompacted(pruned, true); err != nil {
				return beforeCount, beforeCount, err
			}
			return beforeCount, len(pruned), nil
		}
	}
	local := tools.RedactOutput(deterministicSummary(older)) + factSections(facts)
	compacted := withSummary(local, e.Messages[split:])
	compacted[0].CompactFacts = facts
	if err := e.commitCompacted(compacted, opts.auto); err != nil {
		return beforeCount, beforeCount, err
	}
	return beforeCount, len(compacted), nil
}

// splitRecentIndex returns the first index of the messages kept verbatim by a
// compaction. It backs off so the kept part never starts with an orphaned tool
// result or an image-only user message.
func splitRecentIndex(msgs []model.Message) int {
	return keepFrom(msgs, len(msgs)-compactRecentMessages)
}

// keepFrom backs a split off to the start of the group it would cut: a tool
// result is never kept without the assistant turn that asked for it, and the
// kept part never starts with an image-only user message. A native replay
// envelope rides on that assistant turn, so the group is what keeps it
// meaningful for the wire that produced it.
func keepFrom(msgs []model.Message, split int) int {
	// The window may open on an assistant turn or a plain user turn, never
	// inside a tool group: a tool result, or a user turn carrying parts,
	// belongs to the assistant that issued the calls, and an intervening
	// system message does not end that group.
	for split > 1 && (msgs[split].Role == "tool" || msgs[split].Role == "system" || (msgs[split].Role == "user" && len(msgs[split].ContentParts) > 0)) {
		split--
	}
	return split
}

func withSummary(summary string, recent []model.Message) []model.Message {
	compacted := make([]model.Message, 0, len(recent)+1)
	compacted = append(compacted, model.Message{Role: "system", Content: summary})
	return append(compacted, recent...)
}

// Best-effort compaction tolerates disk failures, never a history ownership conflict.
func (e *Engine) commitCompacted(msgs []model.Message, bestEffort bool) error {
	err := e.persistMessages(msgs)
	if err != nil && (!bestEffort || errors.Is(err, ErrReadOnlySession) || errors.Is(err, store.ErrRevisionConflict)) {
		return err
	}
	e.Messages = msgs
	return nil
}

func (e *Engine) persistMessages(msgs []model.Message) error {
	if e.ReadOnlyHistory {
		return ErrReadOnlySession
	}
	if e.Store == nil || e.SessionID == "" {
		return nil
	}
	var persisted []model.Message
	for i, m := range msgs {
		if len(m.ContentParts) == 0 {
			continue
		}
		clean := persistableMessage(m)
		if len(clean.ContentParts) == 0 {
			if persisted == nil {
				persisted = append([]model.Message(nil), msgs...)
			}
			persisted[i] = clean
		}
	}
	if persisted == nil {
		persisted = msgs
	}
	rev, err := e.Store.ReplaceMessages(e.SessionID, persisted, e.StoreRevision)
	if err != nil {
		return err
	}
	e.StoreRevision = rev
	return nil
}

// pruneEarlierToolOutputs replaces the bodies of the oldest bulky tool messages
// before split with a marker plus a short excerpt until the history fits the
// budgets again. Message count, order and metadata are preserved. It reports
// false when pruning cannot bring the history within budget.
func pruneEarlierToolOutputs(msgs []model.Message, split, charLimit, tokenLimit int) ([]model.Message, bool) {
	pruned := append([]model.Message(nil), msgs...)
	chars := 0
	quarters := 0
	for _, m := range pruned {
		chars += messageChars(m)
		if tokenLimit > 0 {
			quarters += messageTokenQuarters(m)
		}
	}
	for i := 0; i < split; i++ {
		if pruned[i].Role != "tool" || pruned[i].ToolFailed || strings.Contains(pruned[i].Content, `"spilled":true`) {
			continue
		}
		body := prunedToolBody(pruned[i].Content)
		if body == "" {
			continue
		}
		chars += len(body) - len(pruned[i].Content)
		if tokenLimit > 0 {
			quarters += textTokenQuarters(body) - textTokenQuarters(pruned[i].Content)
		}
		pruned[i].Content = body
		if withinAutoCompactBudget(chars, (quarters+2)/4, charLimit, tokenLimit) {
			return pruned, true
		}
	}
	return nil, false
}

// prunedToolBody shrinks a bulky tool body to a marker plus a head/tail excerpt.
// It returns "" when the body is too short for the replacement to be smaller.
func prunedToolBody(content string) string {
	if content == "" || strings.HasPrefix(content, "[pruned earlier tool output ") {
		return ""
	}
	body := fmt.Sprintf("[pruned earlier tool output (%d chars) after summarizer failure]\n%s",
		utf8.RuneCountInString(content), TrimHeadTail(content, prunedToolBodyChars))
	if len(body) >= len(content) || utf8.RuneCountInString(body) >= utf8.RuneCountInString(content) {
		return ""
	}
	return body
}

// reasoningModelFamilies are lowercased substrings shared by the public
// reasoning model families.
var reasoningModelFamilies = []string{
	"gpt-5", "-r1", "reasoner", "thinking", "qwq", "glm-4.5", "glm-5", "kimi-k2",
}

// isReasoningModel reports whether modelID belongs to a public reasoning model
// family, by a family substring or by an o1, o3 or o4 name token.
func isReasoningModel(modelID string) bool {
	id := strings.ToLower(modelID)
	for _, family := range reasoningModelFamilies {
		if strings.Contains(id, family) {
			return true
		}
	}
	for _, token := range strings.FieldsFunc(id, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		switch token {
		case "o1", "o3", "o4":
			return true
		}
	}
	return false
}

// CompactionReasoningEffort returns the reasoning effort a compaction request
// sends for modelID: "low" for a reasoning model, which would otherwise spend
// its default, higher, effort on a plain summary, and "none" for every other
// model. "none" is omitted on the wire.
func CompactionReasoningEffort(modelID string) string {
	if isReasoningModel(modelID) {
		return "low"
	}
	return "none"
}

func (e *Engine) compactTimeout() time.Duration {
	if e != nil && e.CompactTimeout > 0 {
		return e.CompactTimeout
	}
	return DefaultCompactTimeout
}

// prepareCompactOlder clones older and shrinks bulky tool outputs, tool call
// arguments, reasoning, local thinking, and image payloads before constructing
// the compaction prompt without mutating the caller's message slice. The
// native envelope goes with the reasoning: the transcript is plain text, and
// a signed block must never reach a wire other than the one that signed it.
func prepareCompactOlder(older []model.Message) []model.Message {
	if len(older) == 0 {
		return nil
	}
	prepared := make([]model.Message, len(older))
	toolsSeen := 0
	for i := len(older) - 1; i >= 0; i-- {
		m := older[i]
		m.ReasoningContent = ""
		m.ReasoningSource = ""
		m.LyonThinking = ""
		m.LyonElapsedMS = 0
		m.Native = nil
		if m.Role == "tool" {
			toolsSeen++
			limit := compactToolOutputMaxBytes
			if toolsSeen > 6 {
				limit = 1024
			}
			m.Content = trimBytesHeadTail(m.Content, limit)
		}
		if len(m.ToolCalls) > 0 {
			calls := make([]model.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				if len(tc.Function.Arguments) > compactToolCallArgsMaxBytes {
					tc.Function.Arguments = trimBytesHeadTail(tc.Function.Arguments, compactToolCallArgsMaxBytes)
				}
				calls[j] = tc
			}
			m.ToolCalls = calls
		}
		if len(m.ContentParts) > 0 {
			parts := make([]model.ContentPart, len(m.ContentParts))
			for j, cp := range m.ContentParts {
				if cp.Type == "image_url" || cp.ImageURL != nil {
					parts[j] = model.ContentPart{Type: "text", Text: "[image]"}
					continue
				}
				parts[j] = cp
			}
			m.ContentParts = parts
		}
		prepared[i] = m
	}
	return prepared
}

func (e *Engine) summarizeWithModel(ctx context.Context, older []model.Message) string {
	client := e.CurrentClient()
	if client == nil {
		return ""
	}
	transcript := formatTranscript(prepareCompactOlder(older))
	modelID := e.CurrentModel()
	req := model.ChatRequest{
		Model:           modelID,
		SessionID:       e.cacheScope(),
		ReasoningEffort: CompactionReasoningEffort(modelID),
		Messages: []model.Message{
			{
				Role:    "system",
				Content: "Summarize the earlier conversation faithfully using structured bullet points (<= 800 words). Preserve ALL exact identifiers, codes, rules, constraints, configuration values, decisions, file paths, and open tasks verbatim. Do not omit or paraphrase exact tokens/codes/numbers.",
			},
			{
				Role:    "user",
				Content: "Summarize this conversation history:\n\n" + transcript,
			},
		},
	}
	compactCtx, cancel := context.WithTimeout(ctx, e.compactTimeout())
	defer cancel()

	summarizeClient := client.CloneWithMaxRetries(min(client.MaxRetries, 1))
	resp, err := summarizeClient.StreamChat(compactCtx, req, nil)
	if err != nil || resp == nil {
		return ""
	}
	e.AddUsage(resp.Usage)
	e.SetLastPromptTokens(resp.Usage.CompletionTokens)
	return strings.TrimSpace(resp.Content)
}

func formatTranscript(msgs []model.Message) string {
	const budget = 128*1024 - 1024 // reserve the instructions
	goal, summary, facts := -1, -1, -1
	for i, m := range msgs {
		if goal < 0 && m.Role == "user" {
			goal = i
		}
		if m.Role == "system" {
			summary = i
		}
		if m.CompactFacts != nil {
			facts = i
		}
	}
	lines := make([]string, len(msgs))
	remaining := budget
	for _, priority := range []bool{true, false} {
		for i := len(msgs) - 1; i >= 0 && remaining > 64; i-- {
			if (i == 0 || i == goal || i == summary || i == facts || i >= len(msgs)-10) != priority {
				continue
			}
			m := msgs[i]
			line := m.Role + ": " + messageLine(m)
			if i == facts && hasCompactFacts(m.CompactFacts) {
				sections := factSections(m.CompactFacts)
				if !strings.Contains(line, sections) {
					line += sections
				}
			}
			lines[i] = trimBytesHeadTail(line, min(remaining-1, budget/14-1)) + "\n"
			remaining -= len(lines[i])
		}
	}
	return strings.TrimRight(strings.Join(lines, ""), "\n")
}

func messageLine(m model.Message) string {
	text := m.Content
	if strings.TrimSpace(text) == "" && len(m.ContentParts) > 0 {
		var parts []string
		for _, cp := range m.ContentParts {
			switch cp.Type {
			case "text":
				if cp.Text != "" {
					parts = append(parts, cp.Text)
				}
			case "image_url":
				parts = append(parts, "[image]")
			}
		}
		text = strings.Join(parts, " ")
	}
	if strings.TrimSpace(text) == "" && len(m.ToolCalls) > 0 {
		var names []string
		for _, tc := range m.ToolCalls {
			names = append(names, tc.Function.Name)
		}
		text = "tool_calls: " + strings.Join(names, ", ")
	}
	text = strings.Join(strings.Fields(text), " ")
	line := TrimHeadTail(text, transcriptLineChars)
	if m.Role == "tool" && len(line) > compactToolOutputMaxBytes {
		line = trimBytesHeadTail(line, compactToolOutputMaxBytes)
	}
	return line
}

func deterministicSummary(older []model.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Conversation summary: %d earlier messages compacted]\n", len(older))
	for _, m := range older {
		line := messageLine(m)
		if line == "" {
			fmt.Fprintf(&b, "- %s\n", m.Role)
			continue
		}
		fmt.Fprintf(&b, "- %s: %s\n", m.Role, line)
	}
	return strings.TrimRight(b.String(), "\n")
}

var errorAnchor = regexp.MustCompile(`(?i)\b(error|fail(?:ed|ure)?|panic|traceback|assertion|exception|fatal)(?:\b|_)`)
var outputID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func separateLineMetadata(text string) (string, string) {
	line, rest, ok := strings.Cut(text, "\n")
	if !ok || len(line) <= 16<<10 {
		return text, ""
	}
	var meta struct {
		Lines       int  `json:"total_lines"`
		Spilled     bool `json:"spilled"`
		Unavailable bool `json:"spill_unavailable"`
	}
	if json.Unmarshal([]byte(rest), &meta) != nil || meta.Lines != 1 || (!meta.Spilled && !meta.Unavailable) {
		return text, ""
	}
	return line + "\n", strings.TrimSpace(rest)
}

func (e *Engine) compactFacts(messages []model.Message) *model.CompactFacts {
	f := &model.CompactFacts{}
	calls := make(map[string]model.ToolCall)
	for _, m := range messages {
		if m.CompactFacts != nil {
			*f = *m.CompactFacts
			f.Files, f.Spills = slices.Clone(f.Files), slices.Clone(f.Spills)
		}
		for _, tc := range m.ToolCalls {
			calls[tc.ID] = tc
		}
		if m.Role != "tool" {
			continue
		}
		tc := calls[m.ToolCallID]
		name := m.Name
		if name == "" {
			name = tc.Function.Name
		}
		failed := m.ToolFailed || strings.HasPrefix(m.Content, "Error:")
		if failed {
			line, _, _ := strings.Cut(strings.TrimSpace(m.Content), "\n")
			for l := range strings.SplitSeq(m.Content, "\n") {
				if errorAnchor.MatchString(l) {
					line = l
					break
				}
			}
			f.LastError = name + ": " + TrimHeadTail(tools.RedactOutput(line), 500)
		} else if name == "write_file" || name == "edit_file" || name == "apply_patch" {
			paths := classify(tc).paths
			if name == "apply_patch" {
				var args struct{ Patch string }
				if json.Unmarshal([]byte(tc.Function.Arguments), &args) == nil {
					paths = tools.PatchTargets(args.Patch)
				}
			}
			for _, p := range paths {
				if !slices.Contains(f.Files, p) {
					f.Files = append(f.Files, p)
				}
			}
		}
		if name != "shell" && name != "grep_search" && name != "read_file" {
			continue
		}
		body := m.Content
		if m.OutputMetadata != "" {
			body = m.OutputMetadata
		}
		for l := range strings.SplitSeq(body, "\n") {
			if !strings.Contains(l, `"spilled"`) {
				continue
			}
			var meta struct {
				Spilled bool   `json:"spilled"`
				ID      string `json:"output_id"`
				Lines   int    `json:"total_lines"`
				Anchors []int  `json:"anchor_lines"`
			}
			if json.Unmarshal([]byte(l), &meta) == nil && meta.Spilled && outputID.MatchString(meta.ID) {
				anchors, _ := json.Marshal(meta.Anchors)
				row := fmt.Sprintf("%s total_lines=%d anchor_lines=%s", meta.ID, meta.Lines, anchors)
				if !slices.Contains(f.Spills, row) {
					f.Spills = append(f.Spills, row)
				}
			}
		}
	}
	if e.Todos != nil {
		f.Tasks = e.Todos.List()
	} else {
		f.Tasks = tools.RestoreTodos(e.Messages).List()
	}
	if len(f.Tasks) == 0 {
		f.Tasks = nil
	}
	return f
}

func factSections(f *model.CompactFacts) string {
	var b strings.Builder
	b.WriteString("\n[open_tasks]\n")
	for _, item := range f.Tasks {
		if item.Status == "pending" || item.Status == "in_progress" {
			fmt.Fprintf(&b, "%s (%s): %s\n", item.ID, item.Status, tools.RedactOutput(item.Content))
		}
	}
	fmt.Fprintf(&b, "[modified_files]\n%s\n[last_error]\n%s\n[spilled_outputs]\n%s", strings.Join(f.Files, "\n"), f.LastError, strings.Join(f.Spills, "\n"))
	return b.String()
}

// fallbackFactsHeader opens the facts-only summary that pruning leaves in
// front of a history without an earlier summary.
const fallbackFactsHeader = "[Session facts preserved across compaction]"

// hasCompactFacts reports whether f carries anything a fallback summary shows
// or a later compaction restores.
func hasCompactFacts(f *model.CompactFacts) bool {
	return f != nil && (len(f.Files) > 0 || len(f.Spills) > 0 || f.LastError != "" || len(f.Tasks) > 0)
}

// withPrunedFacts puts exactly one fallback summary in front of a history
// whose earlier tool bodies pruning is about to shrink. A summary left by an
// earlier compaction keeps its conversation text and has its fact sections
// refreshed, so a repeated pruning never stacks a stale copy; without one, a
// facts-only system message is prepended. The verbatim recent part keeps its
// messages; the returned index is where it starts in the new slice.
func withPrunedFacts(msgs []model.Message, split int, facts *model.CompactFacts) ([]model.Message, int) {
	lead := fallbackFactsHeader
	kept := make([]model.Message, 0, len(msgs)+1)
	for i, m := range msgs {
		if i < split && m.CompactFacts != nil {
			if text := strings.TrimSuffix(m.Content, factSections(m.CompactFacts)); strings.TrimSpace(text) != "" {
				lead = text
			}
			continue
		}
		kept = append(kept, m)
	}
	out := append([]model.Message{{Role: "system", Content: lead + factSections(facts), CompactFacts: facts}}, kept...)
	return out, split + len(out) - len(msgs)
}
