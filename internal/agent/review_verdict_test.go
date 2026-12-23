package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
)

func TestAuditVerdict(t *testing.T) {
	isolateAgentTest(t)
	for _, tc := range []struct {
		content string
		pass    bool
	}{
		{"PASS", true},
		{"  pass: verified  ", true},
		{"Pass：已验证", true},
		{"pAsS\r\nchecked", true},
		{"PASS all checks", true},
		{"���", false},
		{"I cannot verify", false},
		{"NOT PASS", false},
		{"FAILED\nPASS", false},
		{"PARTIAL: missing evidence", false},
		{"BLOCKED", false},
		{"PASSED", false},
		{"PASSING", false},
		{"PASS_1", false},
		{"PASS/FAIL", false},
		{"PASS未验证", false},
		{":PASS", false},
		{" \n", false},
	} {
		fs := newFakeServer(t, respondChat(tc.content, "", nil, model.Usage{}))
		e := &Engine{Client: fs.client()}
		_, rejected := e.audit(context.Background(), "review", "", "request", nil, Hooks{})
		if rejected == tc.pass {
			t.Errorf("audit(%q): rejected = %t, want %t", tc.content, rejected, !tc.pass)
		}
	}
}

func TestAuditRedactsOutput(t *testing.T) {
	isolateAgentTest(t)
	const key = "synthetic-test-key"
	for _, content := range []string{
		"PASS: " + key + " " + key + " data:image/png;base64,QUJD",
		"FAILED: DATA:IMAGE/jpeg;base64,\nQUJD " + key,
		"FAILED: " + strings.Repeat("x", 2030) + key,
	} {
		fs := newFakeServer(t, respondChat(content, "", nil, model.Usage{}))
		e := &Engine{Client: fs.client()}
		e.Client.APIKey = key
		got, rejected := e.audit(context.Background(), "review", "", "request", nil, Hooks{})
		if rejected != strings.HasPrefix(content, "FAILED") || len(got) > 2048 {
			t.Errorf("unexpected rejection or length: rejected=%t bytes=%d", rejected, len(got))
		}
		for _, forbidden := range []string{"synthetic", "data:image", "qujd"} {
			if strings.Contains(strings.ToLower(got), forbidden) {
				t.Error("audit echoed sensitive output")
			}
		}
	}
}
