package mcp

import (
	"encoding/json"
	"testing"
)

func TestSanitizeToolSchema(t *testing.T) {
	dirty := json.RawMessage(`{"anyOf":[{"type":"object"}],"properties":{"server":{"type":"string"}},"required":["server","ghost"]}`)
	clean := sanitizeToolSchema(dirty)
	var obj map[string]any
	if err := json.Unmarshal(clean, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if obj["type"] != "object" {
		t.Fatalf("type = %v, want object", obj["type"])
	}
	if _, bad := obj["anyOf"]; bad {
		t.Fatal("anyOf was not stripped")
	}
	req, _ := obj["required"].([]any)
	if len(req) != 1 || req[0] != "server" {
		t.Fatalf("required = %v, want [server]", req)
	}
}
