package model

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

const geminiTestKey = "AIza-test-key-0123456789abcdefghij"

func geminiClient(srvURL, key string) *Client {
	c := NewClient(srvURL, key, "gemini", "en")
	c.RetryBaseDelay = 1
	return c
}

func toolDefs(raw string) []ToolDef {
	return []ToolDef{{Type: "function", Function: FunctionDef{Name: "lookup", Description: "look it up", Parameters: json.RawMessage(raw)}}}
}

// TestGeminiRouteAndHeaders covers the endpoint normalization, the single
// credential header and the query that carries only alt=sse.
func TestGeminiRouteAndHeaders(t *testing.T) {
	for _, tc := range []struct {
		base, model, wantPath string
	}{
		{"", "gemini-2.0-flash", "/v1beta/models/gemini-2.0-flash:streamGenerateContent"},
		{"/v1beta", "gemini-2.0-flash", "/v1beta/models/gemini-2.0-flash:streamGenerateContent"},
		{"/v1", "gemini-2.0-flash", "/v1/models/gemini-2.0-flash:streamGenerateContent"},
		{"/models", "gemini-2.0-flash", "/v1beta/models/gemini-2.0-flash:streamGenerateContent"},
		{"/models/gemini-2.0-flash", "gemini-2.0-flash", "/v1beta/models/gemini-2.0-flash:streamGenerateContent"},
		{"/models/gemini-2.0-flash:streamGenerateContent", "gemini-2.0-flash", "/v1beta/models/gemini-2.0-flash:streamGenerateContent"},
		{"/v1beta/models/gemini-2.0-flash:generateContent", "gemini-2.0-flash", "/v1beta/models/gemini-2.0-flash:streamGenerateContent"},
		{"/v1beta/models/gemini-2.0-flash:streamGenerateContent?alt=sse", "gemini-2.0-flash", ""},
		{"/google/v1beta", "models/gemini-2.0-flash", "/google/v1beta/models/gemini-2.0-flash:streamGenerateContent"},
	} {
		t.Run(tc.base+"|"+tc.model, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, geminiText("ok", goldenUsage)...) })
			if tc.wantPath == "" {
				// A query in the configured endpoint is refused outright.
				_, err := geminiClient(srv.URL+tc.base, geminiTestKey).StreamChat(context.Background(), ChatRequest{Model: tc.model, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
				if !errors.Is(err, errInvalidEndpoint) || m.count() != 0 {
					t.Fatalf("%v after %d requests", err, m.count())
				}
				return
			}
			resp, err := geminiClient(srv.URL+tc.base, geminiTestKey).StreamChat(context.Background(), ChatRequest{Model: tc.model, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			if err != nil || resp.Content != "ok" {
				t.Fatalf("%+v %v", resp, err)
			}
			reqs := m.take()
			if len(reqs) != 1 || reqs[0].method != http.MethodPost || reqs[0].path != tc.wantPath || reqs[0].query != "alt=sse" {
				t.Fatalf("requests = %+v", reqs)
			}
			h := reqs[0].headerValues()
			if h["x-goog-api-key"] != geminiTestKey || h["authorization"] != "" {
				t.Fatalf("headers = %v", h)
			}
			if !strings.HasPrefix(h["accept"], "text/event-stream") {
				t.Fatalf("accept = %q", h["accept"])
			}
			if strings.Contains(reqs[0].path, geminiTestKey) || strings.Contains(reqs[0].query, geminiTestKey) {
				t.Fatal("credential in URL")
			}
		})
	}
	t.Run("conflicting model in the copied path", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
		_, err := geminiClient(srv.URL+"/v1beta/models/gemini-1.5-pro:streamGenerateContent", geminiTestKey).StreamChat(context.Background(), ChatRequest{Model: "gemini-2.0-flash", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if !errors.Is(err, errConflictingModel) || m.count() != 0 {
			t.Fatalf("%v after %d requests", err, m.count())
		}
	})
	t.Run("missing key sends nothing", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
		_, err := geminiClient(srv.URL, "").StreamChat(context.Background(), ChatRequest{Model: "gemini-2.0-flash", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if !errors.Is(err, errMissingCredential) || m.count() != 0 {
			t.Fatalf("%v after %d requests", err, m.count())
		}
	})
	t.Run("model id is path-escaped", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, geminiText("ok", goldenUsage)...) })
		if _, err := geminiClient(srv.URL, geminiTestKey).StreamChat(context.Background(), ChatRequest{Model: "gemini 2.0", Messages: []Message{{Role: "user", Content: "hi"}}}, nil); err != nil {
			t.Fatal(err)
		}
		r := m.take()[0]
		if !strings.HasSuffix(r.escaped, "/models/gemini%202.0:streamGenerateContent") || r.path != "/v1beta/models/gemini 2.0:streamGenerateContent" {
			t.Fatalf("path = %s (%s)", r.escaped, r.path)
		}
	})
}

// TestGeminiBodyShape checks what the body must and must not carry.
func TestGeminiBodyShape(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, geminiText("ok", goldenUsage)...) })
	c := geminiClient(srv.URL, geminiTestKey)
	if err := c.Configure(Options{MaxTokens: intp(1234)}); err != nil {
		t.Fatal(err)
	}
	req := ChatRequest{Model: "gemini-2.5-flash", Messages: []Message{{Role: "system", Content: "S"}, {Role: "user", Content: "hi"}}, Tools: toolDefs(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`), Temperature: floatp(0.2)}
	if _, err := c.StreamChat(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	body := m.take()[0].body
	for _, absent := range []string{"model", "stream", "temperature", "top_p", "tool_choice", "safetySettings", "cachedContent"} {
		if _, has := body[absent]; has {
			t.Fatalf("body carries %q: %v", absent, body)
		}
	}
	if dig(body, "systemInstruction.parts.0.text") != "S" {
		t.Fatalf("systemInstruction = %v", body["systemInstruction"])
	}
	gen := asMap(body["generationConfig"])
	wantGen := map[string]any{"candidateCount": json.Number("1"), "maxOutputTokens": json.Number("1234")}
	if !reflect.DeepEqual(gen, wantGen) {
		t.Fatalf("generationConfig = %v, want %v", gen, wantGen)
	}
	if dig(body, "contents.0.role") != "user" || dig(body, "contents.0.parts.0.text") != "hi" {
		t.Fatalf("contents = %v", body["contents"])
	}
	if dig(body, "tools.0.functionDeclarations.0.name") != "lookup" || dig(body, "tools.0.functionDeclarations.0.parameters.type") != "OBJECT" {
		t.Fatalf("tools = %v", body["tools"])
	}
}

// TestGeminiThinkingConfig maps the effort to the model family: Gemini 3
// takes a level, earlier models a token budget, and no effort sends nothing.
func TestGeminiThinkingConfig(t *testing.T) {
	for _, tc := range []struct {
		model, effort string
		want          map[string]any
	}{
		{"gemini-2.5-flash", "", nil},
		{"gemini-2.5-flash", "none", nil},
		{"gemini-2.5-flash", "low", map[string]any{"includeThoughts": true, "thinkingBudget": json.Number("1024")}},
		{"gemini-2.5-pro", "high", map[string]any{"includeThoughts": true, "thinkingBudget": json.Number("8192")}},
		{"gemini-3-pro-preview", "low", map[string]any{"includeThoughts": true, "thinkingLevel": "LOW"}},
		{"gemini-3-pro-preview", "medium", map[string]any{"includeThoughts": true, "thinkingLevel": "LOW"}},
		{"gemini-3-pro-preview", "high", map[string]any{"includeThoughts": true, "thinkingLevel": "HIGH"}},
		{"gemini-3-pro-preview", "max", map[string]any{"includeThoughts": true, "thinkingLevel": "HIGH"}},
		{"GEMINI-3-ULTRA", "low", map[string]any{"includeThoughts": true, "thinkingLevel": "LOW"}},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, geminiText("ok", goldenUsage)...) })
			if _, err := geminiClient(srv.URL, geminiTestKey).StreamChat(context.Background(), ChatRequest{Model: tc.model, Messages: []Message{{Role: "user", Content: "hi"}}, ReasoningEffort: tc.effort}, nil); err != nil {
				t.Fatal(err)
			}
			gen := asMap(m.take()[0].body["generationConfig"])
			got, has := gen["thinkingConfig"]
			if tc.want == nil {
				if has {
					t.Fatalf("thinkingConfig sent without an effort: %v", got)
				}
				return
			}
			if !has || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("thinkingConfig = %#v, want %#v", got, tc.want)
			}
		})
	}
	t.Run("probe sends no thinkingConfig", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, geminiText("OK", goldenUsage)...) })
		if err := geminiClient(srv.URL, geminiTestKey).Probe(context.Background(), "gemini-2.5-flash"); err != nil {
			t.Fatal(err)
		}
		gen := asMap(m.take()[0].body["generationConfig"])
		if _, has := gen["thinkingConfig"]; has || gen["maxOutputTokens"] != json.Number("16") {
			t.Fatalf("probe generationConfig = %v", gen)
		}
	})
}

// TestGeminiSignaturesAndCalls: every part's thoughtSignature is kept as a
// sibling in the envelope and replayed in position; an idless call gets a
// synthetic ID locally and never an id on the wire; a real upstream ID
// rides both the call and its functionResponse, whose name comes from the
// matching call rather than from the result.
func TestGeminiSignaturesAndCalls(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			sse(w,
				data(`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"pondering","thoughtSignature":"sig-thought"},{"text":"Sure,","thoughtSignature":"sig-text"},{"functionCall":{"name":"lookup","args":{"q":"a"},"id":"call-real-1"},"thoughtSignature":"sig-call-a"},{"functionCall":{"name":"lookup","args":{"q":"b"}},"thoughtSignature":"sig-call-b"}]},"index":0}]}`),
				data(`{"candidates":[{"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}`),
			)
			return
		}
		sse(w, geminiText("done", goldenUsage)...)
	})
	c := geminiClient(srv.URL, geminiTestKey)
	var events []StreamEvent
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "gemini-2.5-flash", Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "Sure," || resp.ReasoningContent != "pondering" {
		t.Fatalf("%+v", resp)
	}
	var kinds []string
	for _, ev := range events {
		kinds = append(kinds, string(ev.Type))
	}
	if strings.Join(kinds, ",") != "thinking,text,usage" {
		t.Fatalf("events = %v", kinds)
	}
	if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].ID != "call-real-1" || !isSyntheticCallID(resp.ToolCalls[1].ID) || resp.ToolCalls[1].ID == resp.ToolCalls[0].ID {
		t.Fatalf("calls = %+v", resp.ToolCalls)
	}
	if resp.Native == nil || resp.Native.API != "gemini" || len(resp.Native.Parts) != 4 {
		t.Fatalf("envelope = %+v", resp.Native)
	}
	wantSigs := []string{"sig-thought", "sig-text", "sig-call-a", "sig-call-b"}
	for i, p := range resp.Native.Parts {
		if p.ThoughtSignature != wantSigs[i] {
			t.Fatalf("part %d = %+v, want signature %s", i, p, wantSigs[i])
		}
	}
	if resp.Native.Parts[0].Kind != "thought" || resp.Native.Parts[1].Kind != "text" || resp.Native.Parts[2].Kind != "call" || resp.Native.Parts[3].Kind != "call" {
		t.Fatalf("part kinds = %+v", resp.Native.Parts)
	}

	// The result message carries no name: the wire must still name the
	// function from the call it answers.
	assistant := Message{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls, Native: resp.Native}
	results := []Message{
		{Role: "tool", ToolCallID: "call-real-1", Content: "A"},
		{Role: "tool", ToolCallID: resp.ToolCalls[1].ID, Content: "B", ToolFailed: true},
	}
	msgs := []Message{{Role: "user", Content: "hi"}, assistant, results[0], results[1], {Role: "user", Content: "next"}}
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "gemini-2.5-flash", Messages: msgs}, nil); err != nil {
		t.Fatal(err)
	}
	body := m.take()[1].body
	model := asArr(dig(body, "contents.1.parts"))
	if len(model) != 4 {
		t.Fatalf("model parts = %v", model)
	}
	if dig(model[0], "thought") != true || dig(model[0], "text") != "pondering" || dig(model[0], "thoughtSignature") != "sig-thought" {
		t.Errorf("thought part = %v", model[0])
	}
	if dig(model[1], "text") != "Sure," || dig(model[1], "thoughtSignature") != "sig-text" {
		t.Errorf("text part = %v", model[1])
	}
	if dig(model[2], "functionCall.name") != "lookup" || dig(model[2], "functionCall.args.q") != "a" || dig(model[2], "functionCall.id") != "call-real-1" || dig(model[2], "thoughtSignature") != "sig-call-a" {
		t.Errorf("first call = %v", model[2])
	}
	if dig(model[3], "functionCall.args.q") != "b" || dig(model[3], "thoughtSignature") != "sig-call-b" {
		t.Errorf("second call = %v", model[3])
	}
	if _, has := asMap(asMap(model[3])["functionCall"])["id"]; has {
		t.Errorf("a synthetic ID must never ride the wire: %v", model[3])
	}
	user := asArr(dig(body, "contents.2.parts"))
	if len(user) != 3 {
		t.Fatalf("user parts = %v", user)
	}
	if fr := asMap(asMap(user[0])["functionResponse"]); fr["name"] != "lookup" || dig(fr, "response.output") != "A" || fr["id"] != "call-real-1" {
		t.Errorf("first response = %v", user[0])
	}
	if fr := asMap(asMap(user[1])["functionResponse"]); fr["name"] != "lookup" || dig(fr, "response.error") != "B" {
		t.Errorf("second response = %v", user[1])
	}
	if _, has := asMap(asMap(user[1])["functionResponse"])["id"]; has {
		t.Errorf("an idless call's response carries no id: %v", user[1])
	}
	if dig(user[2], "text") != "next" {
		t.Errorf("trailing user text = %v", user[2])
	}
	raw, _ := encodeJSON(body)
	for _, leak := range []string{resp.ToolCalls[1].ID, "lyon_native", "reasoning_source"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("%q reached the wire: %s", leak, raw)
		}
	}
}

// TestGeminiSchemaSanitizer projects a tool schema onto the Gemini subset:
// property names are never filtered (even one named type), types are upper
// cased, unions become nullable or anyOf, local refs expand, unsupported
// keys vanish, and required is filtered and deduped.
func TestGeminiSchemaSanitizer(t *testing.T) {
	schema := `{
		"$schema":"https://json-schema.org/draft/2020-12/schema",
		"title":"Lookup","$id":"x","additionalProperties":false,"default":{},
		"type":"object",
		"properties":{
			"type":{"type":"string","enum":["a","b"],"format":"regex","title":"T","default":"a","examples":["a"],"strict":true},
			"count":{"type":["integer","null"],"minimum":1,"maximum":5,"multipleOf":2},
			"kind":{"type":["string","number"]},
			"nested":{"$ref":"#/$defs/item","description":"an item"},
			"legacy":{"$ref":"#/definitions/old"},
			"escaped":{"$ref":"#/$defs/a~1b"},
			"tilde":{"$ref":"#/$defs/a~0b"},
			"list":{"type":"array","items":{"$ref":"#/$defs/item"},"minItems":1,"uniqueItems":true},
			"sole":{"$ref":"#/$defs/~0"},
			"flag":{"type":"boolean"},
			"plain":{"description":"no type"},
			"one":{"oneOf":[{"type":"string"},{"type":"null"}]},
			"choice":{"anyOf":[{"type":"string"},{"type":"integer"}]},
			"deep":{"type":"object","properties":{"inner":{"type":"object","properties":{"leaf":{"type":"string"}}}}}
		},
		"required":["type","missing","count","type","plain"],
		"$defs":{"item":{"type":"object","properties":{"id":{"type":"string"}}},"a/b":{"type":"string"},"a~b":{"type":"integer"},"~":{"type":"boolean"}},
		"definitions":{"old":{"type":"string"}}
	}`
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, geminiText("ok", goldenUsage)...) })
	if _, err := geminiClient(srv.URL, geminiTestKey).StreamChat(context.Background(), ChatRequest{Model: "gemini-2.0-flash", Messages: []Message{{Role: "user", Content: "hi"}}, Tools: toolDefs(schema)}, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := encodeJSON(m.take()[0].body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	params := asMap(dig(body, "tools.0.functionDeclarations.0.parameters"))
	if params["type"] != "OBJECT" {
		t.Fatalf("root = %v", params)
	}
	for _, gone := range []string{"$schema", "title", "$id", "additionalProperties", "default", "$defs", "definitions"} {
		if _, has := params[gone]; has {
			t.Errorf("root keeps %s: %v", gone, params)
		}
	}
	props := asMap(params["properties"])
	wantNames := []string{"choice", "count", "deep", "escaped", "flag", "kind", "legacy", "list", "nested", "one", "plain", "sole", "tilde", "type"}
	if len(props) != len(wantNames) {
		t.Fatalf("properties = %v", props)
	}
	for _, name := range wantNames {
		if props[name] == nil {
			t.Errorf("property %q filtered out: %v", name, props)
		}
	}
	if !reflect.DeepEqual(props["type"], map[string]any{"type": "STRING", "enum": []any{"a", "b"}}) {
		t.Errorf("property named type = %v", props["type"])
	}
	if !reflect.DeepEqual(props["count"], map[string]any{"type": "INTEGER", "nullable": true}) {
		t.Errorf("nullable pair = %v", props["count"])
	}
	if !reflect.DeepEqual(props["kind"], map[string]any{"anyOf": []any{map[string]any{"type": "STRING"}, map[string]any{"type": "NUMBER"}}}) {
		t.Errorf("simple union = %v", props["kind"])
	}
	if !reflect.DeepEqual(props["nested"], map[string]any{"type": "OBJECT", "description": "an item", "properties": map[string]any{"id": map[string]any{"type": "STRING"}}}) {
		t.Errorf("$defs ref = %v", props["nested"])
	}
	if !reflect.DeepEqual(props["legacy"], map[string]any{"type": "STRING"}) {
		t.Errorf("definitions ref = %v", props["legacy"])
	}
	if !reflect.DeepEqual(props["escaped"], map[string]any{"type": "STRING"}) || !reflect.DeepEqual(props["tilde"], map[string]any{"type": "INTEGER"}) {
		t.Errorf("JSON Pointer escaping = %v / %v", props["escaped"], props["tilde"])
	}
	if !reflect.DeepEqual(props["sole"], map[string]any{"type": "BOOLEAN"}) {
		t.Errorf("a lone ~0 segment = %v", props["sole"])
	}
	if !reflect.DeepEqual(props["list"], map[string]any{"type": "ARRAY", "items": map[string]any{"type": "OBJECT", "properties": map[string]any{"id": map[string]any{"type": "STRING"}}}}) {
		t.Errorf("array = %v", props["list"])
	}
	if !reflect.DeepEqual(props["one"], map[string]any{"type": "STRING", "nullable": true}) {
		t.Errorf("oneOf with null = %v", props["one"])
	}
	if !reflect.DeepEqual(props["choice"], map[string]any{"anyOf": []any{map[string]any{"type": "STRING"}, map[string]any{"type": "INTEGER"}}}) {
		t.Errorf("anyOf = %v", props["choice"])
	}
	if !reflect.DeepEqual(props["plain"], map[string]any{"description": "no type"}) {
		t.Errorf("type-less node = %v", props["plain"])
	}
	if dig(props["deep"], "properties.inner.properties.leaf.type") != "STRING" {
		t.Errorf("deep nesting = %v", props["deep"])
	}
	if !reflect.DeepEqual(params["required"], []any{"type", "count", "plain"}) {
		t.Errorf("required = %v, want filtered and deduped", params["required"])
	}

	// Unit level: the shapes that get no parameters at all.
	for _, tc := range []struct {
		name, schema string
	}{
		{"remote ref", `{"type":"object","properties":{"a":{"$ref":"https://example.com/schema.json"}}}`},
		{"unresolved local ref", `{"type":"object","properties":{"a":{"$ref":"#/$defs/missing"}}}`},
		{"ref to a non-schema", `{"type":"object","properties":{"a":{"$ref":"#/$defs/x"}},"$defs":{"x":"string"}}`},
		{"cyclic ref", `{"type":"object","properties":{"a":{"$ref":"#/$defs/a"}},"$defs":{"a":{"type":"object","properties":{"b":{"$ref":"#/$defs/a"}}}}}`},
		{"allOf", `{"type":"object","properties":{"a":{"allOf":[{"type":"string"}]}}}`},
		{"not", `{"type":"object","properties":{"a":{"not":{"type":"string"}}}}`},
		{"ambiguous oneOf", `{"type":"object","properties":{"a":{"oneOf":[{"type":"string"},{"type":"integer"}]}}}`},
		{"unknown type", `{"type":"object","properties":{"a":{"type":"file"}}}`},
		{"non-string enum", `{"type":"object","properties":{"a":{"type":"string","enum":[1,2]}}}`},
		{"array items not a schema", `{"type":"object","properties":{"a":{"type":"array","items":["string"]}}}`},
		{"root not an object", `{"type":"string"}`},
		{"root without properties", `{"type":"object"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var params map[string]any
			if err := json.Unmarshal([]byte(tc.schema), &params); err != nil {
				t.Fatal(err)
			}
			if got, err := geminiParameters(params); err == nil || !errors.Is(err, ErrInvalidTool) || got != nil {
				t.Fatalf("parameters = %v err = %v, want an invalid-tool error", got, err)
			}
		})
	}
	t.Run("zero-argument tool omits parameters", func(t *testing.T) {
		if got, err := geminiParameters(nil); got != nil || err != nil {
			t.Fatalf("parameters = %v err = %v", got, err)
		}
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, geminiText("ok", goldenUsage)...) })
		tools := []ToolDef{{Type: "function", Function: FunctionDef{Name: "ping"}}}
		if _, err := geminiClient(srv.URL, geminiTestKey).StreamChat(context.Background(), ChatRequest{Model: "gemini-2.0-flash", Messages: []Message{{Role: "user", Content: "hi"}}, Tools: tools}, nil); err != nil {
			t.Fatal(err)
		}
		decl := asMap(dig(m.take()[0].body, "tools.0.functionDeclarations.0"))
		if _, has := decl["parameters"]; has || decl["name"] != "ping" {
			t.Fatalf("declaration = %v", decl)
		}
	})
	t.Run("source schema is not mutated", func(t *testing.T) {
		var params map[string]any
		_ = json.Unmarshal([]byte(`{"type":"object","properties":{"a":{"type":"string","default":"x"}},"required":["b"]}`), &params)
		before, _ := encodeJSON(params)
		out, err := geminiParameters(params)
		if err != nil {
			t.Fatal(err)
		}
		after, _ := encodeJSON(params)
		if string(before) != string(after) {
			t.Fatalf("source mutated:\n%s\n%s", before, after)
		}
		if _, has := asMap(asMap(out["properties"])["a"])["default"]; has {
			t.Fatalf("default kept: %v", out)
		}
	})
}

// TestGeminiDecoderUsage reads STOP followed by trailing usageMetadata and
// merges cumulative counters by replacing only present fields: 20 prompt,
// 7 cached, 5 candidates, 2 thoughts, 27 total.
func TestGeminiDecoderUsage(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		sse(w,
			data(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Hel"}]},"index":0}],"usageMetadata":{"promptTokenCount":20,"totalTokenCount":21}}`),
			": keepalive comment\n\n",
			data(`{"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]},"index":0},{"content":{"role":"model","parts":[{"text":"other candidate"}]},"index":1}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":5,"thoughtsTokenCount":2,"cachedContentTokenCount":7,"totalTokenCount":27}}`),
			data(`{"candidates":[{"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":20,"cachedContentTokenCount":7,"candidatesTokenCount":5,"thoughtsTokenCount":2,"totalTokenCount":27}}`),
			data(`{"candidates":[{}],"usageMetadata":{"promptTokenCount":20,"cachedContentTokenCount":7,"candidatesTokenCount":5,"thoughtsTokenCount":2,"totalTokenCount":27}}`),
		)
	})
	c := geminiClient(srv.URL, geminiTestKey)
	var events []StreamEvent
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "gemini-2.0-flash", Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatal(err)
	}
	want := Usage{PromptTokens: 20, CachedTokens: 7, CompletionTokens: 7, ReasoningTokens: 2, TotalTokens: 27}
	if resp.Content != "Hello" || resp.Usage != want {
		t.Fatalf("%+v", resp)
	}
	var kinds []string
	for _, ev := range events {
		kinds = append(kinds, string(ev.Type))
	}
	if strings.Join(kinds, ",") != "text,text,usage" {
		t.Fatalf("events = %v", kinds)
	}
	// Nothing was signed, so there is nothing only this provider can read
	// back: the next request rebuilds the turn from the canonical history.
	if resp.Native != nil {
		t.Fatalf("unsigned reply must not carry an envelope: %+v", resp.Native)
	}
	if n := len(m.take()); n != 1 {
		t.Fatalf("%d requests", n)
	}
}

// TestGeminiWholeJSONFallback accepts a single GenerateContentResponse.
func TestGeminiWholeJSONFallback(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"t","thoughtSignature":"s1"},{"text":"whole"},{"functionCall":{"name":"lookup","args":{"q":"x"}},"thoughtSignature":"s2"}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}`))
	})
	c := geminiClient(srv.URL, geminiTestKey)
	var events []StreamEvent
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "gemini-2.0-flash", Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "whole" || resp.ReasoningContent != "t" || len(resp.ToolCalls) != 1 || !isSyntheticCallID(resp.ToolCalls[0].ID) {
		t.Fatalf("%+v", resp)
	}
	if resp.Usage != (Usage{PromptTokens: 2, CompletionTokens: 3, TotalTokens: 5}) {
		t.Fatalf("usage = %+v", resp.Usage)
	}
	var kinds []string
	for _, ev := range events {
		kinds = append(kinds, string(ev.Type))
	}
	if strings.Join(kinds, ",") != "thinking,text,usage" {
		t.Fatalf("events = %v", kinds)
	}
	if resp.Native == nil || resp.Native.Parts[2].ThoughtSignature != "s2" {
		t.Fatalf("envelope = %+v", resp.Native)
	}
	if n := len(m.take()); n != 1 {
		t.Fatalf("%d requests", n)
	}
}

// TestGeminiNegativeStreams covers the refusals: safety, missing STOP,
// partial arguments, output after the finish, non-STOP reasons and
// provider errors with their status.
func TestGeminiNegativeStreams(t *testing.T) {
	for _, tc := range []struct {
		name       string
		chunks     []string
		want       error
		wantCode   string
		wantStatus int
		retry      bool
	}{
		{name: "missing STOP", chunks: []string{data(`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"index":0}]}`)}, want: ErrTruncatedStream},
		{name: "safety block", chunks: []string{data(`{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[{"content":{"parts":[{"text":"x"}]},"index":0}]}`)}, wantCode: "SAFETY", wantStatus: 200},
		{name: "non-STOP finish", chunks: []string{data(`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"MAX_TOKENS","index":0}]}`)}, wantCode: "MAX_TOKENS", wantStatus: 200},
		{name: "malformed function call", chunks: []string{data(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"q":"a"}}}]},"finishReason":"MALFORMED_FUNCTION_CALL","index":0}]}`)}, wantCode: "MALFORMED_FUNCTION_CALL", wantStatus: 200},
		{name: "functionCall args not an object", chunks: []string{data(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":["q"]}}]},"finishReason":"STOP","index":0}]}`)}, want: errStreamMalformed},
		{name: "functionCall args as a partial string", chunks: []string{data(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":"{\"q\":"}}]},"finishReason":"STOP","index":0}]}`)}, want: errStreamMalformed},
		{name: "functionCall without a name", chunks: []string{data(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"q":"a"}}}]},"finishReason":"STOP","index":0}]}`)}, want: errStreamMalformed},
		{name: "output after STOP", chunks: []string{data(`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP","index":0}]}`), data(`{"candidates":[{"content":{"parts":[{"text":"late"}]},"index":0}]}`)}, want: errStreamMalformed},
		{name: "empty reply", chunks: []string{data(`{"candidates":[{"finishReason":"STOP","index":0}]}`)}, want: ErrTruncatedStream, retry: true},
		{name: "error object", chunks: []string{data(`{"error":{"code":400,"message":"bad","status":"INVALID_ARGUMENT"}}`)}, wantCode: "INVALID_ARGUMENT", wantStatus: 400},
		{name: "error object transient", chunks: []string{data(`{"error":{"code":503,"message":"busy","status":"UNAVAILABLE"}}`)}, wantCode: "UNAVAILABLE", wantStatus: 503, retry: true},
		// Without a status name the numeric code is the HTTP status; a 5xx
		// stays transient and a 4xx stays final.
		{name: "error object numeric 503", chunks: []string{data(`{"error":{"code":503,"message":"busy"}}`)}, wantStatus: 503, retry: true},
		{name: "error object numeric 400", chunks: []string{data(`{"error":{"code":400,"message":"bad"}}`)}, wantStatus: 400},
		{name: "not JSON", chunks: []string{data(`<html>`)}, want: errStreamMalformed},
		{name: "trailing garbage after JSON", chunks: []string{data(`{"candidates":[]} {"x":1}`)}, want: errStreamMalformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, tc.chunks...) })
			c := geminiClient(srv.URL, geminiTestKey)
			c.MaxRetries = 1
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "gemini-2.0-flash", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			if err == nil || resp != nil {
				t.Fatalf("accepted: %+v", resp)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if tc.wantCode != "" || tc.wantStatus != 0 {
				// A retry-marked error must still match as the APIError it
				// wraps, and must keep the upstream message.
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.Code != tc.wantCode || apiErr.StatusCode != tc.wantStatus || !strings.Contains(err.Error(), apiErr.Message) {
					t.Fatalf("%v, want code %s status %d", err, tc.wantCode, tc.wantStatus)
				}
			}
			if isRetryableStreamErr(err) != tc.retry {
				t.Fatalf("retry = %v for %v", isRetryableStreamErr(err), err)
			}
			wantSends := 1
			if tc.retry {
				wantSends = 2
			}
			if m.count() != wantSends {
				t.Fatalf("%d sends, want %d", m.count(), wantSends)
			}
		})
	}
	t.Run("HTTP error document", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			jsonError(w, http.StatusForbidden, `{"error":{"code":403,"message":"key `+geminiTestKey+` denied","status":"PERMISSION_DENIED"}}`)
		})
		c := geminiClient(srv.URL, geminiTestKey)
		_, err := c.StreamChat(context.Background(), ChatRequest{Model: "gemini-2.0-flash", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != 403 || apiErr.Code != "PERMISSION_DENIED" {
			t.Fatalf("%v", err)
		}
		if strings.Contains(err.Error(), geminiTestKey) || isRetryableStreamErr(err) || m.count() != 1 {
			t.Fatalf("%v sends=%d", err, m.count())
		}
	})
	t.Run("SSE framing is required unless JSON", func(t *testing.T) {
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("{}"))
		})
		_, err := geminiClient(srv.URL, geminiTestKey).StreamChat(context.Background(), ChatRequest{Model: "gemini-2.0-flash", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if !errors.Is(err, errStreamMalformed) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("MAX_TOKENS is fine for a probe with text", func(t *testing.T) {
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			sse(w, data(`{"candidates":[{"content":{"parts":[{"text":"OK"}]},"finishReason":"MAX_TOKENS","index":0}]}`))
		})
		if err := geminiClient(srv.URL, geminiTestKey).Probe(context.Background(), "gemini-2.0-flash"); err != nil {
			t.Fatal(err)
		}
	})
}

// TestGeminiThreeCollapsesUnsignedToolExchange: Gemini 3 refuses foreign
// function calls, so an unsigned tool history becomes inert user text and
// its results leave the wire; a signed exchange replays normally.
// TestGeminiUnsignedProviderIDSealsAndReplays pins the unsigned envelope:
// a provider id on an unsigned call is kept, the next turn replays that
// id, and a reply from another profile is never replayed.
func TestGeminiUnsignedProviderIDSealsAndReplays(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			sse(w,
				data(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_upstream_1","name":"lookup","args":{"q":"x"}}}]}, "index":0}]}`),
				data(`{"candidates":[{"finishReason":"STOP","index":0}]}`))
			return
		}
		sse(w, geminiText("ok", goldenUsage)...)
	})
	c := geminiClient(srv.URL, geminiTestKey)
	if err := c.Configure(Options{Profile: "work"}); err != nil {
		t.Fatal(err)
	}
	first, err := c.StreamChat(context.Background(), ChatRequest{Model: "gemini-2.5-flash", Messages: []Message{{Role: "user", Content: "q1"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Native == nil || first.Native.Source == "" || first.Native.V != 1 {
		t.Fatalf("unsigned provider-id reply must seal an envelope: %+v", first.Native)
	}
	if len(first.ToolCalls) != 1 || first.ToolCalls[0].ID != "call_upstream_1" {
		t.Fatalf("provider id lost: %+v", first.ToolCalls)
	}
	m.take()
	turn := []Message{{Role: "user", Content: "q1"}, assistantOf(first), result("call_upstream_1", "out", false), {Role: "user", Content: "q2"}}
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "gemini-2.5-flash", Messages: turn}, nil); err != nil {
		t.Fatal(err)
	}
	raw := string(m.take()[0].raw)
	if !strings.Contains(raw, `"functionCall"`) || !strings.Contains(raw, `"call_upstream_1"`) {
		t.Fatalf("unsigned exchange must replay the provider id: %s", raw)
	}
	// The same exchange under another profile is a different source: the
	// envelope is ignored, and the visible history still replays the call.
	other := geminiClient(srv.URL, geminiTestKey)
	if err := other.Configure(Options{Profile: "home"}); err != nil {
		t.Fatal(err)
	}
	if otherNativeSource(other) == first.Native.Source {
		t.Fatal("two profiles must not share a replay source")
	}
}

func otherNativeSource(c *Client) string {
	u, err := url.Parse(c.RawBaseURL)
	if err != nil {
		return "invalid:" + err.Error()
	}
	return (&identity{api: APIGemini, root: splitRoot(u), model: "gemini-2.5-flash", auth: AuthAPIKey, key: c.APIKey, profile: c.profile}).source()
}

func TestGeminiThreeCollapsesUnsignedToolExchange(t *testing.T) {
	unsigned := []Message{
		{Role: "user", Content: "q1"},
		call("c1", "lookup", `{"q":"x"}`), result("c1", "out", false),
		{Role: "user", Content: "q2"},
	}
	signed := []Message{
		{Role: "user", Content: "q1"},
		call("c1", "lookup", `{"q":"x"}`),
		result("c1", "out", false),
		{Role: "user", Content: "q2"},
	}
	for _, tc := range []struct {
		name, model string
		msgs        []Message
		collapse    bool
	}{
		{"gemini-3 unsigned collapses", "gemini-3-pro-preview", unsigned, true},
		{"gemini-3 signed replays", "gemini-3-pro-preview", signed, false},
		{"gemini-2.5 unsigned replays", "gemini-2.5-flash", unsigned, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				if n == 1 && tc.name == "gemini-3 signed replays" {
					sse(w, data(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"q":"x"}},"thoughtSignature":"sig-c1"}]},"index":0}]}`), data(`{"candidates":[{"finishReason":"STOP","index":0}]}`))
					return
				}
				sse(w, geminiText("ok", goldenUsage)...)
			})
			c := geminiClient(srv.URL, geminiTestKey)
			msgs := tc.msgs
			if tc.name == "gemini-3 signed replays" {
				// Take the envelope from a real signed reply so it is bound
				// to this client's source.
				first, err := c.StreamChat(context.Background(), ChatRequest{Model: tc.model, Messages: msgs[:1]}, nil)
				if err != nil || first.Native == nil {
					t.Fatalf("%+v %v", first, err)
				}
				m.take()
				msgs = []Message{msgs[0], assistantOf(first), result(first.ToolCalls[0].ID, "out", false), msgs[3]}
			}
			if _, err := c.StreamChat(context.Background(), ChatRequest{Model: tc.model, Messages: msgs}, nil); err != nil {
				t.Fatal(err)
			}
			raw := string(m.take()[0].raw)
			if tc.collapse {
				if !strings.Contains(raw, "[Prior tool exchange]") || strings.Contains(raw, "functionCall") || strings.Contains(raw, "functionResponse") || strings.Contains(raw, `"model"`) {
					t.Fatalf("unsigned exchange must collapse to user text: %s", raw)
				}
				var body map[string]any
				_ = json.Unmarshal([]byte(raw), &body)
				// The collapsed exchange is user text, so every turn is a user
				// turn and the strict alternation merges them into one.
				contents := asArr(body["contents"])
				if len(contents) != 1 || dig(contents[0], "role") != "user" || len(asArr(dig(contents[0], "parts"))) != 3 {
					t.Fatalf("contents = %v", contents)
				}
				return
			}
			if strings.Contains(raw, "[Prior tool exchange]") || !strings.Contains(raw, "functionResponse") {
				t.Fatalf("exchange must replay: %s", raw)
			}
			if tc.name == "gemini-3 signed replays" && !strings.Contains(raw, `"thoughtSignature":"sig-c1"`) {
				t.Fatalf("signed exchange must replay its signature: %s", raw)
			}
		})
	}
}

// TestGeminiListPaged walks the models listing with pageToken in the query
// and the key in the header only, on every page.
func TestGeminiListPaged(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if r.URL.Path != "/v1beta/models" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("x-goog-api-key") != geminiTestKey || r.Header.Get("Authorization") != "" {
			t.Errorf("headers = %v", r.Header)
		}
		q := r.URL.Query()
		if q.Get("key") != "" || strings.Contains(r.URL.RawQuery, geminiTestKey) || len(q) > 1 {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			if q.Get("pageToken") != "" {
				t.Errorf("first page query = %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-b","supportedGenerationMethods":["generateContent","streamGenerateContent"]},{"name":"models/text-embedding","supportedGenerationMethods":["embedContent"]},{"name":"models/gemini-a"}],"nextPageToken":"tok en+2"}`))
		case 2:
			if q.Get("pageToken") != "tok en+2" {
				t.Errorf("second page query = %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-c","supportedGenerationMethods":["generateContent"]},{"name":"models/gemini-a"}],"nextPageToken":""}`))
		default:
			t.Errorf("unexpected third page")
		}
	})
	models, err := geminiClient(srv.URL, geminiTestKey).ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 3 || models[0].ID != "gemini-a" || models[1].ID != "gemini-b" || models[2].ID != "gemini-c" {
		t.Fatalf("models = %+v", models)
	}
	if n := len(m.take()); n != 2 {
		t.Fatalf("%d requests", n)
	}
	for _, tc := range []struct {
		name, page string
	}{
		{"repeating cursor", `{"models":[{"name":"models/m"}],"nextPageToken":"same"}`},
		{"no models array", `{"data":[]}`},
		{"non-object entry", `{"models":["x"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, _ int) {
				if r.URL.Query().Get("pageToken") != "" {
					// A repeating cursor must be the second and last page.
					_, _ = w.Write([]byte(`{"models":[]}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.page))
			})
			_, err := geminiClient(srv.URL, geminiTestKey).ListModels(context.Background())
			if !errors.Is(err, errStreamMalformed) {
				t.Fatalf("%v, want malformed", err)
			}
		})
	}
	t.Run("cursor is escaped once", func(t *testing.T) {
		seen := make(chan *url.URL, 2)
		_, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = w.Write([]byte(`{"models":[{"name":"models/m"}],"nextPageToken":"a&b=c d"}`))
				return
			}
			seen <- r.URL
			_, _ = w.Write([]byte(`{"models":[]}`))
		})
		if _, err := geminiClient(srv.URL, geminiTestKey).ListModels(context.Background()); err != nil {
			t.Fatal(err)
		}
		u := <-seen
		if q := u.Query(); q.Get("pageToken") != "a&b=c d" || len(q) != 1 {
			t.Fatalf("query = %s", u.RawQuery)
		}
	})
}
