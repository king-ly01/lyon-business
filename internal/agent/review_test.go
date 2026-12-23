package agent

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
)

func TestIndependentAudits(t *testing.T) {
	isolateAgentTest(t)
	usage := model.Usage{TotalTokens: 7}
	fs := newFakeServer(t,
		respondChat("", "", []model.ToolCall{makeToolCall("1", "mcp_image", `{}`)}, usage),
		respondChat("PARTIAL frame clipped", "", nil, usage),
		respondChat("PASS invented", "", nil, usage),
		respondChat("PARTIAL missing runtime", "", nil, usage),
		respondChat("not verified", "", nil, usage))
	e := &Engine{Client: fs.client(), Model: "main", VisionModel: "vision", ReviewModel: "review", Registry: tools.NewRegistry(), Workspace: t.TempDir()}
	e.Registry.Register(testRichTool{})
	reported := 0
	res, err := e.RunTurn(context.Background(), "build game", Hooks{OnUsage: func(u model.Usage) { reported += u.TotalTokens }})
	if err != nil || res.Usage.TotalTokens != 35 || reported != 35 || !strings.HasPrefix(res.Response, "Acceptance: UNVERIFIED") {
		t.Fatalf("%+v %v usage %d", res, err, reported)
	}
	for i, id := range []string{"main", "vision", "main", "review", "main"} {
		body := fs.requestBody(i)
		req := decodeRequest(t, body)
		if req["model"] != id || (id != "main" && req["tools"] != nil) || (id == "vision") != strings.Contains(string(body), "data:image/") {
			t.Fatalf("wrong routing at %d: %s", i, body)
		}
	}
	if !strings.Contains(string(fs.requestBody(2)), "frame clipped") || !strings.Contains(string(fs.requestBody(4)), "missing runtime") || strings.Contains(string(fs.requestBody(3)), "invented") {
		t.Fatal("review isolation or feedback lost")
	}
}

func TestAuditDegradation(t *testing.T) {
	isolateAgentTest(t)
	for _, failure := range []fakeResponseFunc{
		func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			http.Error(w, "upstream error", http.StatusForbidden)
		},
		respondChat("PASS", "", []model.ToolCall{makeToolCall("x", "write_file", `{"path":"unsafe"}`)}, model.Usage{}),
	} {
		fs := newFakeServer(t, respondChat("", "", []model.ToolCall{makeToolCall("1", "mcp_image", `{}`)}, model.Usage{}), failure, respondChat("done", "", nil, model.Usage{}))
		e := &Engine{Client: fs.client(), Model: "main", VisionModel: "vision", Workspace: t.TempDir(), Registry: tools.NewRegistry()}
		e.Registry.Register(testRichTool{})
		res, err := e.RunTurn(context.Background(), "show image", Hooks{})
		if err != nil || res.Response != "done" || !strings.Contains(string(fs.requestBody(2)), "unavailable") || len(toolMessages(e)) != 1 {
			t.Fatalf("%+v %v", res, err)
		}
	}
}
