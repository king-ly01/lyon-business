package model

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const azureTestKey = "azure-test-key-0123456789abcdef"

func azureClient(srvURL, selector, key string) *Client {
	c := NewClient(srvURL, key, selector, "en")
	c.RetryBaseDelay = 1
	return c
}

// TestAzureRouteShapes walks the endpoints a user copies from the portal
// and the docs: each must land on exactly one versioned route with the
// deployment in the chat path, or in the Responses body, and with exactly
// one credential header.
func TestAzureRouteShapes(t *testing.T) {
	const chatPath = "/openai/deployments/gpt-4o/chat/completions"
	for _, tc := range []struct {
		base, selector, model, wantPath, wantQuery string
	}{
		{"", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/openai", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/openai/", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/openai/v1", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/openai/deployments/gpt-4o", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/openai/deployments/gpt-4o/", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/openai/deployments/gpt-4o/chat/completions", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/openai/deployments/gpt-4o/responses", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/openai/responses", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/openai/v1/responses", "azure", "gpt-4o", chatPath, "api-version=2024-10-21"},
		{"/proxy", "azure", "gpt-4o", "/proxy" + chatPath, "api-version=2024-10-21"},
		{"/proxy/openai", "azure", "gpt-4o", "/proxy" + chatPath, "api-version=2024-10-21"},
		{"/proxy/openai/deployments/gpt-4o", "azure", "gpt-4o", "/proxy" + chatPath, "api-version=2024-10-21"},
		{"", "azure", "gpt-4o-mini(2024-07-18)", "/openai/deployments/gpt-4o-mini%282024-07-18%29/chat/completions", "api-version=2024-10-21"},

		{"", "azure-responses", "gpt-5", "/openai/responses", "api-version=2025-03-01-preview"},
		{"/openai", "azure-responses", "gpt-5", "/openai/responses", "api-version=2025-03-01-preview"},
		{"/openai/deployments/gpt-5", "azure-responses", "gpt-5", "/openai/responses", "api-version=2025-03-01-preview"},
		{"/openai/deployments/gpt-5/chat/completions", "azure-responses", "gpt-5", "/openai/responses", "api-version=2025-03-01-preview"},
		{"/openai/deployments/gpt-5/responses", "azure-responses", "gpt-5", "/openai/responses", "api-version=2025-03-01-preview"},
		{"/openai/responses", "azure-responses", "gpt-5", "/openai/responses", "api-version=2025-03-01-preview"},
		{"/openai/responses/", "azure-responses", "gpt-5", "/openai/responses", "api-version=2025-03-01-preview"},
		{"/openai/v1", "azure-responses", "gpt-5", "/openai/v1/responses", "api-version=2025-03-01-preview"},
		{"/openai/v1/", "azure-responses", "gpt-5", "/openai/v1/responses", "api-version=2025-03-01-preview"},
		{"/openai/v1/responses", "azure-responses", "gpt-5", "/openai/v1/responses", "api-version=2025-03-01-preview"},
		{"/proxy", "azure-responses", "gpt-5", "/proxy/openai/responses", "api-version=2025-03-01-preview"},
		{"/proxy/openai/v1", "azure-responses", "gpt-5", "/proxy/openai/v1/responses", "api-version=2025-03-01-preview"},
	} {
		t.Run(tc.selector+"|"+tc.base+"|"+tc.model, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				azureScript(tc.selector).text(w, "ok", goldenUsage)
			})
			c := azureClient(srv.URL+tc.base, tc.selector, azureTestKey)
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: tc.model, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			if err != nil || resp.Content != "ok" {
				t.Fatalf("%+v %v", resp, err)
			}
			reqs := m.take()
			if len(reqs) != 1 {
				t.Fatalf("%d requests", len(reqs))
			}
			r := reqs[0]
			if r.method != http.MethodPost || r.escaped != tc.wantPath || r.query != tc.wantQuery {
				t.Fatalf("request = %s %s?%s, want POST %s?%s", r.method, r.escaped, r.query, tc.wantPath, tc.wantQuery)
			}
			h := r.headerValues()
			if h["api-key"] != azureTestKey || h["authorization"] != "" {
				t.Fatalf("headers = %v", h)
			}
			if strings.Contains(r.path+r.query, azureTestKey) {
				t.Fatal("credential in URL")
			}
			body := r.body
			if tc.selector == "azure" {
				if _, has := body["model"]; has {
					t.Fatalf("deployment is in the path; body carries model: %v", body["model"])
				}
			} else if body["model"] != tc.model {
				t.Fatalf("responses model = %v, want %s", body["model"], tc.model)
			}
		})
	}
	t.Run("copied deployment differs from the model", func(t *testing.T) {
		for _, base := range []string{"/openai/deployments/other", "/openai/deployments/other/chat/completions"} {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
			c := azureClient(srv.URL+base, "azure", azureTestKey)
			_, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			if !errors.Is(err, errConflictingDeployment) || m.count() != 0 {
				t.Fatalf("%s: %v after %d requests", base, err, m.count())
			}
			if strings.Contains(err.Error(), azureTestKey) {
				t.Fatalf("credential in error: %v", err)
			}
		}
	})
	t.Run("missing key sends nothing", func(t *testing.T) {
		for _, selector := range []string{"azure", "azure-responses"} {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
			_, err := azureClient(srv.URL, selector, "").StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			if !errors.Is(err, errMissingCredential) || m.count() != 0 {
				t.Fatalf("%s: %v after %d requests", selector, err, m.count())
			}
		}
	})
}

// azureScript is the matrix wire script for one of the two Azure routes.
func azureScript(selector string) wireScript {
	if selector == "azure-responses" {
		return scriptFor(APIAzureResponses)
	}
	return scriptFor(APIAzure)
}

// TestAzureAuthModes: exactly one credential header rides a request: the
// api-key header by default, or a Bearer token when the profile says so.
func TestAzureAuthModes(t *testing.T) {
	for _, selector := range []string{"azure", "azure-responses"} {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { azureScript(selector).text(w, "ok", goldenUsage) })
		c := azureClient(srv.URL, selector, azureTestKey)
		if err := c.Configure(Options{AuthMode: AuthBearer}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil); err != nil {
			t.Fatal(err)
		}
		h := m.take()[0].headerValues()
		if h["authorization"] != "Bearer "+azureTestKey || h["api-key"] != "" {
			t.Fatalf("%s headers = %v", selector, h)
		}
		// The explicit default is the same as saying nothing.
		if err := c.Configure(Options{AuthMode: AuthAPIKey}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil); err != nil {
			t.Fatal(err)
		}
		h = m.take()[0].headerValues()
		if h["api-key"] != azureTestKey || h["authorization"] != "" {
			t.Fatalf("%s headers = %v", selector, h)
		}
		// A sigv4 binding is Bedrock's alone.
		if err := c.Configure(Options{AuthMode: AuthSigV4}); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("%s: sigv4 = %v", selector, err)
		}
	}
	t.Run("auth mode on a non-Azure route is refused", func(t *testing.T) {
		for _, selector := range []string{"chat", "responses", "anthropic", "gemini", "ollama"} {
			c := NewClient("https://example.com", azureTestKey, selector, "en")
			for _, mode := range []string{AuthAPIKey, AuthBearer} {
				if err := c.Configure(Options{AuthMode: mode}); !errors.Is(err, ErrInvalidOptions) {
					t.Fatalf("%s/%s = %v", selector, mode, err)
				}
			}
		}
	})
}

// TestAzureAPIVersion: each route has its own default; a profile version
// replaces it and must be a date with an optional -preview suffix.
func TestAzureAPIVersion(t *testing.T) {
	for _, selector := range []string{"azure", "azure-responses"} {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { azureScript(selector).text(w, "ok", goldenUsage) })
		c := azureClient(srv.URL, selector, azureTestKey)
		if err := c.Configure(Options{APIVersion: "2025-04-01-preview"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil); err != nil {
			t.Fatal(err)
		}
		if q := m.take()[0].query; q != "api-version=2025-04-01-preview" {
			t.Fatalf("%s query = %s", selector, q)
		}
	}
	for _, bad := range []string{"latest", "2024-13-01", "2024-10-22-preview-extra", "v1", "2024/10/21", "2024-1-1", "preview"} {
		c := azureClient("https://r.openai.azure.com", "azure", azureTestKey)
		if err := c.Configure(Options{APIVersion: bad}); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("%q accepted: %v", bad, err)
		}
	}
	for _, good := range []string{"2024-10-21", "2025-01-01-preview", " 2025-03-01-preview "} {
		c := azureClient("https://r.openai.azure.com", "azure", azureTestKey)
		if err := c.Configure(Options{APIVersion: good}); err != nil {
			t.Fatalf("%q refused: %v", good, err)
		}
	}
	t.Run("the version never rides the body or a header", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { scriptFor(APIAzure).text(w, "ok", goldenUsage) })
		c := azureClient(srv.URL, "azure", azureTestKey)
		if err := c.Configure(Options{APIVersion: "2025-04-01-preview"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil); err != nil {
			t.Fatal(err)
		}
		r := m.take()[0]
		if _, has := r.body["api_version"]; has {
			t.Fatalf("api_version in body: %v", r.body)
		}
		for k, v := range r.headerValues() {
			if strings.Contains(k+v, "2025-04-01") {
				t.Fatalf("api-version in header %s: %s", k, v)
			}
		}
	})
}

// TestAzureRejectsEndpointQuery: a base that already carries a query, a
// fragment or credentials never reaches the wire; the version is set by
// the client alone.
func TestAzureRejectsEndpointQuery(t *testing.T) {
	for _, base := range []string{"?api-version=2024-10-21", "#frag", "/openai?api-version=2024-10-21&x=1"} {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
		for _, selector := range []string{"azure", "azure-responses"} {
			c := azureClient(srv.URL+base, selector, azureTestKey)
			_, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			if !errors.Is(err, errInvalidEndpoint) || m.count() != 0 {
				t.Fatalf("%s %s: %v after %d requests", selector, base, err, m.count())
			}
		}
	}
	t.Run("remote plain http is refused before any request", func(t *testing.T) {
		c := azureClient("http://r.openai.azure.com", "azure", azureTestKey)
		_, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if !errors.Is(err, errInsecureEndpoint) {
			t.Fatalf("%v", err)
		}
	})
}

// TestAzureChatBodyMatchesChatBody: the Azure chat route sends the Chat
// Completions body verbatim minus model, and reads the same answer back.
func TestAzureChatBodyMatchesChatBody(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { scriptFor(APIAzure).text(w, "ok", goldenUsage) })
	req := ChatRequest{
		Model: "gpt-4o",
		Messages: []Message{
			{Role: "system", Content: "S1"}, {Role: "system", Content: "S2"},
			{Role: "user", ContentParts: []ContentPart{{Type: "text", Text: "look"}, {Type: "image_url", ImageURL: &ImageURL{URL: goldenImage}}}},
			call("call_a", "read_file", `{"path":"a.txt"}`),
			result("call_a", "A", false),
			{Role: "user", Content: "go"},
		},
		Tools:           toolDefs(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		ReasoningEffort: "high",
		Temperature:     floatp(0.3),
	}
	if _, err := azureClient(srv.URL, "chat", azureTestKey).StreamChat(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	chatBody := m.take()[0].body
	azureResp, err := azureClient(srv.URL, "azure", azureTestKey).StreamChat(context.Background(), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	azureBody := m.take()[0].body
	if chatBody["model"] != "gpt-4o" {
		t.Fatalf("chat model = %v", chatBody["model"])
	}
	delete(chatBody, "model")
	if !reflect.DeepEqual(chatBody, azureBody) {
		t.Fatalf("azure body differs from chat body minus model:\nchat  = %v\nazure = %v", chatBody, azureBody)
	}
	if azureResp.Content != "ok" || azureResp.Usage != goldenUsage || azureResp.Native != nil {
		t.Fatalf("%+v", azureResp)
	}
	if _, sent := azureBody["reasoning_effort"]; sent {
		t.Fatal("gpt-4o does not accept reasoning_effort")
	}
	for _, k := range []string{"stream", "messages", "tools", "temperature"} {
		if _, has := azureBody[k]; !has {
			t.Fatalf("azure body lacks %s: %v", k, azureBody)
		}
	}
}

// TestAzureResponsesNeverFallsBackToChat: on Azure a 404 or 405 means a
// missing deployment or a region without Responses, never "retry on chat".
func TestAzureResponsesNeverFallsBackToChat(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			jsonError(w, status, `{"error":{"code":"DeploymentNotFound","message":"The API deployment does not exist."}}`)
		})
		c := azureClient(srv.URL, "azure-responses", azureTestKey)
		c.MaxRetries = 2
		var err error
		for i := 0; i < 2; i++ {
			_, err = c.StreamChat(context.Background(), ChatRequest{Model: "gpt-5", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != status || apiErr.Code != "DeploymentNotFound" {
				t.Fatalf("%d: %v", i, err)
			}
		}
		if c.responsesUnsupported.Load() {
			t.Fatalf("%d: marked Responses as unsupported", status)
		}
		reqs := m.take()
		if len(reqs) != 2 {
			t.Fatalf("%d sends, want 2 (one per call, none on chat)", len(reqs))
		}
		for _, r := range reqs {
			if r.path != "/openai/responses" || strings.Contains(r.path, "chat/completions") {
				t.Fatalf("request path = %s", r.path)
			}
		}
		if isRetryableStreamErr(err) || fallbackWorthy(err) {
			t.Fatalf("%d: retry=%v switch=%v", status, isRetryableStreamErr(err), fallbackWorthy(err))
		}
	}
	t.Run("the same answer on the OpenAI Responses route does fall back", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			jsonError(w, http.StatusNotFound, `{"error":{"code":"not_found","message":"no /responses here"}}`)
		})
		c := azureClient(srv.URL, "responses", azureTestKey)
		c.MaxRetries = 2
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil); err == nil {
			t.Fatal("chat fallback also failed with 404; want the two sends anyway")
		}
		reqs := m.take()
		if len(reqs) != 2 || reqs[0].path != "/responses" || reqs[1].path != "/chat/completions" {
			t.Fatalf("requests = %+v", reqs)
		}
	})
}

// TestAzureErrorClassification: the error document names the failure in
// code, else in innererror; whatever it says about the request comes back
// without the key; 401 is final and 429 is retried on the same route.
func TestAzureErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantCode   string
	}{
		{"code wins over innererror", `{"error":{"code":"content_filter","message":"filtered <key>","innererror":{"code":"ResponsibleAIPolicyViolation"}}}`, "content_filter"},
		{"innererror when no code", `{"error":{"message":"denied <key>","innererror":{"code":"ResponsibleAIPolicyViolation"}}}`, "ResponsibleAIPolicyViolation"},
		{"numeric code", `{"error":{"code":"401","message":"Access denied due to invalid subscription key <key>."}}`, "401"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				jsonError(w, http.StatusUnauthorized, strings.ReplaceAll(tc.body, "<key>", azureTestKey))
			})
			c := azureClient(srv.URL, "azure", azureTestKey)
			c.MaxRetries = 2
			_, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized || apiErr.Code != tc.wantCode {
				t.Fatalf("%v", err)
			}
			if strings.Contains(err.Error(), azureTestKey) || isRetryableStreamErr(err) || fallbackWorthy(err) || m.count() != 1 {
				t.Fatalf("%v sends=%d", err, m.count())
			}
		})
	}
	t.Run("429 retried on the same route", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, n int) {
			if n == 1 {
				jsonError(w, http.StatusTooManyRequests, `{"error":{"code":"429","message":"Requests to the deployment exceed the token rate limit."}}`)
				return
			}
			scriptFor(APIAzure).text(w, "ok", goldenUsage)
		})
		c := azureClient(srv.URL, "azure", azureTestKey)
		c.MaxRetries = 2
		resp, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-4o", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if err != nil || resp.Content != "ok" || m.count() != 2 {
			t.Fatalf("%+v %v after %d sends", resp, err, m.count())
		}
	})
	t.Run("non-JSON error body keeps at most a plain sentence", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, want string
		}{
			{"plain sentence", "The deployment was rejected by the gateway.", "The deployment was rejected by the gateway."},
			{"sentence carrying the key", "The key " + azureTestKey + " was rejected by the gateway", ""},
			{"HTML", "<html><body>Access denied</body></html>", ""},
			{"opaque token", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + azureTestKey, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
					w.Header().Set("Content-Type", "text/plain")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(tc.body))
				})
				c := azureClient(srv.URL, "azure-responses", azureTestKey)
				_, err := c.StreamChat(context.Background(), ChatRequest{Model: "gpt-5", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden || apiErr.Message != tc.want {
					t.Fatalf("%v (message %q, want %q)", err, apiErr.Message, tc.want)
				}
				if strings.Contains(err.Error(), azureTestKey) || m.count() != 1 {
					t.Fatalf("%v sends=%d", err, m.count())
				}
			})
		}
	})
}

// TestAzureListModels: Azure exposes no listing through these routes, so
// the call fails locally without a request.
func TestAzureListModels(t *testing.T) {
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
	for _, selector := range []string{"azure", "azure-responses"} {
		models, err := azureClient(srv.URL, selector, azureTestKey).ListModels(context.Background())
		if !errors.Is(err, ErrUnsupportedList) || models != nil {
			t.Fatalf("%s: %v %v", selector, models, err)
		}
	}
	if m.count() != 0 {
		t.Fatalf("%d requests", m.count())
	}
}
