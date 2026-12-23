package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// bedrockModel is a Claude 3.5 Sonnet v2 on Bedrock: a family ID with a
// version colon, so the route percent-encodes it on the path.
const bedrockModel = "anthropic.claude-3-5-sonnet-20241022-v2:0"

// bedrockARN is an inference profile ARN: colons and slashes, encoded once
// on the path and once more inside the signature.
const bedrockARN = "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-3-5-sonnet-20240620-v1:0"

// emptyPayloadHash is sha256 of no body: what a signed GET carries.
const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// bedrockPair is the golden SigV4 pair, with and without the session.
var (
	bedrockPair        = awsCredentials{AccessKey: "AKIDEXAMPLE", SecretKey: "exampleSecret"}
	bedrockSessionPair = awsCredentials{AccessKey: "AKIDEXAMPLE", SecretKey: "exampleSecret", Session: "SESSIONEXAMPLE"}
	bedrockHi          = []Message{{Role: "user", Content: "hi"}}
)

// clearAWSEnv empties every variable the Bedrock route reads, so a test
// controls its credentials completely.
func clearAWSEnv(t *testing.T) {
	t.Helper()
	for _, n := range []string{awsAccessKeyEnv, awsSecretKeyEnv, awsSessionTokenEnv, awsBearerTokenEnv, "LYONEX_AWS_REGION", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(n, "")
	}
}

func bedrockClient(srvURL, key string) *Client {
	c := NewClient(srvURL, key, "bedrock", "en")
	c.RetryBaseDelay = time.Millisecond
	return c
}

// ---- wire helpers ----

// bedrockFrame is one Converse Stream event on the wire.
func bedrockFrame(eventType, payload string) []byte {
	return encodeEventFrame(bytes.Join([][]byte{hdrStr(eventMessageType, "event"), hdrStr(eventEventType, eventType)}, nil), []byte(payload))
}

// bedrockException is an exception frame: the message and exception types
// with a JSON message, as the runtime sends mid-stream.
func bedrockException(kind, message string) []byte {
	return encodeEventFrame(bytes.Join([][]byte{hdrStr(eventMessageType, "exception"), hdrStr(eventExceptionType, kind)}, nil), []byte(`{"message":`+js(message)+`}`))
}

// eventStream answers with the AWS event stream media type, flushing every
// frame as the runtime does.
func eventStream(w http.ResponseWriter, frames ...[]byte) {
	w.Header().Set("Content-Type", bedrockEventStream)
	flusher, _ := w.(http.Flusher)
	for _, f := range frames {
		_, _ = w.Write(f)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// bedrockContent is a contentBlockStart, Delta or Stop for block idx; the
// second key is the lowercase kind, as the runtime names it.
func bedrockContent(kind string, idx int, payload string) []byte {
	return bedrockFrame("contentBlock"+kind, fmt.Sprintf(`{"contentBlockIndex":%d,%q:%s}`, idx, strings.ToLower(kind), payload))
}

func bedrockTextBlock(idx int, text string) [][]byte {
	return [][]byte{bedrockContent("Start", idx, `{"text":""}`), bedrockContent("Delta", idx, `{"text":`+js(text)+`}`), bedrockContent("Stop", idx, `{}`)}
}

// bedrockText is a complete text reply carrying u in its trailing metadata.
func bedrockText(text string, u Usage) [][]byte {
	return append([][]byte{
		bedrockFrame("messageStart", fmt.Sprintf(`{"role":"assistant","usage":{"inputTokens":%d,"outputTokens":0,"cacheReadInputTokens":0,"cacheWriteInputTokens":0}}`, u.PromptTokens)),
	}, append(bedrockTextBlock(0, text),
		bedrockFrame("messageStop", `{"stopReason":"end_turn"}`),
		bedrockFrame("metadata", fmt.Sprintf(`{"usage":{"inputTokens":%d,"outputTokens":%d,"totalTokens":%d,"cacheReadInputTokens":0,"cacheWriteInputTokens":0}}`, u.PromptTokens, u.CompletionTokens, u.TotalTokens)),
	)...)
}

// bedrockTools is a tool reply: signed reasoning, then two read_file calls
// (the second whole in its start), ending in tool_use.
func bedrockTools() [][]byte {
	return [][]byte{
		bedrockFrame("messageStart", `{"role":"assistant","usage":{"inputTokens":5,"outputTokens":0}}`),
		bedrockContent("Start", 0, `{"reasoningContent":{"reasoningText":{"text":"","signature":""}}}`),
		bedrockContent("Delta", 0, `{"reasoningContent":{"reasoningText":{"text":"read both","signature":"sig-reasoning-A"}}}`),
		bedrockContent("Stop", 0, `{}`),
		bedrockContent("Start", 1, `{"toolUse":{"toolUseId":"call_a","name":"read_file","input":{}}}`),
		bedrockContent("Delta", 1, `{"toolUse":{"input":"{\"path\":\"a.txt\"}"}}`),
		bedrockContent("Stop", 1, `{}`),
		bedrockContent("Start", 2, `{"toolUse":{"toolUseId":"call_b","name":"read_file","input":{"path":"b.txt"}}}`),
		bedrockContent("Stop", 2, `{}`),
		bedrockFrame("messageStop", `{"stopReason":"tool_use"}`),
		bedrockFrame("metadata", `{"usage":{"inputTokens":5,"outputTokens":2,"totalTokens":7}}`),
	}
}

// bedrockSignedTurn is a tool reply whose assistant blocks are redacted
// reasoning, signed reasoning and one call, in that order. The messageStop
// and metadata frames are its last two.
func bedrockSignedTurn() [][]byte {
	return [][]byte{
		bedrockFrame("messageStart", `{"role":"assistant","usage":{"inputTokens":5,"outputTokens":0}}`),
		bedrockContent("Start", 0, `{"reasoningContent":{"redactedContent":"b3BhcXVlLWJsb2I="}}`),
		bedrockContent("Stop", 0, `{}`),
		bedrockContent("Start", 1, `{"reasoningContent":{"reasoningText":{"text":"","signature":""}}}`),
		bedrockContent("Delta", 1, `{"reasoningContent":{"reasoningText":{"text":"plan","signature":"sig-plan"}}}`),
		bedrockContent("Stop", 1, `{}`),
		bedrockContent("Start", 2, `{"toolUse":{"toolUseId":"toolu_1","name":"read_file","input":{"path":"a.txt"}}}`),
		bedrockContent("Stop", 2, `{}`),
		bedrockFrame("messageStop", `{"stopReason":"tool_use"}`),
		bedrockFrame("metadata", `{"usage":{"inputTokens":5,"outputTokens":9,"totalTokens":14}}`),
	}
}

// bedrockSplitText is a text reply whose text arrives over two deltas and
// whose message closes without a metadata frame.
func bedrockSplitText(first, second string) [][]byte {
	return [][]byte{
		bedrockFrame("messageStart", `{"usage":{"inputTokens":1}}`),
		bedrockContent("Start", 0, `{"text":""}`),
		bedrockContent("Delta", 0, `{"text":`+js(first)+`}`),
		bedrockContent("Delta", 0, `{"text":`+js(second)+`}`),
		bedrockContent("Stop", 0, `{}`),
		bedrockFrame("messageStop", `{"stopReason":"end_turn"}`),
	}
}

// bedrockReflectedKey is a tool reply whose reasoning text and call argument
// both carry key.
func bedrockReflectedKey(key string) [][]byte {
	return [][]byte{
		bedrockFrame("messageStart", `{"usage":{"inputTokens":1}}`),
		bedrockContent("Start", 0, `{"reasoningContent":{"reasoningText":{"text":"","signature":""}}}`),
		bedrockContent("Delta", 0, `{"reasoningContent":{"reasoningText":{"text":`+js("use "+key)+`,"signature":"sig"}}}`),
		bedrockContent("Stop", 0, `{}`),
		bedrockContent("Start", 1, `{"toolUse":{"toolUseId":"call_a","name":"read_file","input":{}}}`),
		bedrockContent("Delta", 1, `{"toolUse":{"input":`+js(`{"path":"`+key+`"}`)+`}}`),
		bedrockContent("Stop", 1, `{}`),
		bedrockFrame("messageStop", `{"stopReason":"tool_use"}`),
		bedrockFrame("metadata", `{"usage":{"inputTokens":1,"outputTokens":1}}`),
	}
}

// ---- SigV4 on the wire ----

// reroute sends every request to a loopback double while keeping the
// authority the route signed for as the Host header, so a regional runtime
// is answered by a test server without touching the signature.
type reroute struct {
	target *url.URL
	next   http.RoundTripper
}

func (r reroute) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	u := *req.URL
	u.Scheme, u.Host = r.target.Scheme, r.target.Host
	clone.URL = &u
	clone.RequestURI = ""
	clone.Host = req.URL.Host
	return r.next.RoundTrip(clone)
}

// regionalClient builds a Bedrock client on the official runtime of region
// whose every request is answered by srv with its signature intact.
func regionalClient(srv *httptest.Server, region string) *Client {
	target, _ := url.Parse(srv.URL)
	c := NewClient(BedrockRuntimeRoot(region), "", "bedrock", "en")
	c.RetryBaseDelay = time.Millisecond
	c.HTTPClient = &http.Client{Transport: reroute{target: target, next: http.DefaultTransport}, CheckRedirect: refuseRedirect}
	return c
}

// verifySigV4 recomputes the signature of the request exactly as received
// (method, Host header, escaped path, query, body, content type, date) and
// compares it with the headers; the date seen is appended to dates.
func verifySigV4(t *testing.T, r *http.Request, region string, creds awsCredentials, dates *[]string) {
	t.Helper()
	body, _ := io.ReadAll(r.Body)
	date := r.Header.Get("X-Amz-Date")
	now, err := time.Parse("20060102T150405Z", date)
	if err != nil {
		t.Errorf("x-amz-date %q", date)
		return
	}
	if dates != nil {
		*dates = append(*dates, date)
	}
	res, err := sigv4Sign(sigv4Request{Method: r.Method, Host: r.Host, Path: r.URL.EscapedPath(), RawQuery: r.URL.RawQuery, Body: body,
		ContentType: r.Header.Get("Content-Type"), Region: region, Creds: creds, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Header.Get("Authorization"); got != res.Authorization {
		t.Errorf("authorization\n got %q\nwant %q", got, res.Authorization)
	}
	if got := r.Header.Get("X-Amz-Content-Sha256"); got != res.ContentSHA256 {
		t.Errorf("payload hash %q, want %q", got, res.ContentSHA256)
	}
	if got, want := r.Header.Get("X-Amz-Security-Token"), creds.Session; got != want {
		t.Errorf("security token %q, want %q", got, want)
	}
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer") {
		t.Error("a bearer header on a signed request")
	}
}

// TestBedrockRouteShapes covers the endpoint normalization and the exact
// headers of the bearer wire: the copied /model/{id}/converse-stream suffix
// is stripped however it was pasted, a colon in the ID is percent-encoded,
// and nothing but Authorization carries the credential.
func TestBedrockRouteShapes(t *testing.T) {
	clearAWSEnv(t)
	const key = "bedrock-bearer-key-0123456789"
	const escaped = "/model/anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse-stream"
	for _, tc := range []struct{ base, wantEscaped string }{
		{"", escaped},
		{"/model/anthropic.claude-3-5-sonnet-20241022-v2:0/converse-stream", escaped},
		{"/model/anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse-stream", escaped},
		{"/converse-stream", escaped},
		{"/proxy", "/proxy" + escaped},
		{"/proxy/model/anthropic.claude-3-5-sonnet-20241022-v2:0/converse-stream/", "/proxy" + escaped},
		{"/proxy/converse-stream", "/proxy" + escaped},
	} {
		t.Run(tc.base, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, r *http.Request, _ int) {
				if r.URL.EscapedPath() != tc.wantEscaped {
					t.Errorf("escaped path %q, want %q", r.URL.EscapedPath(), tc.wantEscaped)
				}
				eventStream(w, bedrockText("ok", goldenUsage)...)
			})
			c := bedrockClient(srv.URL+tc.base, key)
			resp, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: bedrockHi}, nil)
			if err != nil || resp == nil || resp.Content != "ok" {
				t.Fatalf("%+v %v", resp, err)
			}
			reqs := m.take()
			if len(reqs) != 1 {
				t.Fatalf("%d requests", len(reqs))
			}
			r := reqs[0]
			if r.method != http.MethodPost || r.query != "" || r.path != "/model/"+bedrockModel+"/converse-stream" && !strings.HasPrefix(r.path, "/proxy/") {
				t.Fatalf("request = %s %s?%s", r.method, r.path, r.query)
			}
			h := r.headerValues()
			if h["authorization"] != "Bearer "+key || h["accept"] != bedrockEventStream || h["content-type"] != "application/json" {
				t.Fatalf("headers = %v", h)
			}
			for _, name := range []string{"x-api-key", "api-key", "x-amz-date", "x-amz-security-token", "anthropic-version"} {
				if h[name] != "" {
					t.Fatalf("%s sent on a bearer route: %v", name, h)
				}
			}
			if _, has := r.body["model"]; has {
				t.Fatalf("the model belongs in the path, not the body: %v", r.body)
			}
		})
	}
	t.Run("a model ID that could reshape the path is refused", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
		c := bedrockClient(srv.URL, key)
		for _, id := range []string{"", "..", "a/../b", "a%2Fb", "a?b", "a#b"} {
			if _, err := c.StreamChat(context.Background(), ChatRequest{Model: id, Messages: bedrockHi}, nil); !errors.Is(err, errInvalidModelID) {
				t.Errorf("%q: %v", id, err)
			}
		}
		if m.count() != 0 {
			t.Fatal("an invalid model ID sent a request")
		}
	})
	t.Run("missing key sends nothing", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { t.Error("unexpected request") })
		c := bedrockClient(srv.URL, "")
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: bedrockHi}, nil); !errors.Is(err, errBedrockCustom) || m.count() != 0 {
			t.Fatalf("%v after %d requests", err, m.count())
		}
		if _, err := c.ListModels(context.Background()); !errors.Is(err, ErrUnsupportedList) || m.count() != 0 {
			t.Fatalf("list: %v after %d requests", err, m.count())
		}
	})
	t.Run("a wrong media type is refused", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { sse(w, data(`{"type":"x"}`)) })
		c := bedrockClient(srv.URL, key)
		c.MaxRetries = 2
		_, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: bedrockHi}, nil)
		if !errors.Is(err, errStreamMalformed) || m.count() != 1 {
			t.Fatalf("%v after %d sends", err, m.count())
		}
	})
}

// TestBedrockSigV4SignsEveryAttempt: the official runtime route signs with
// the ambient pair, the signature matches what the server receives, and a
// retry carries a fresh date: three attempts, three distinct dates, one
// output.
func TestBedrockSigV4SignsEveryAttempt(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv(awsAccessKeyEnv, "AKIDEXAMPLE")
	t.Setenv(awsSecretKeyEnv, "exampleSecret")
	t.Setenv(awsSessionTokenEnv, "SESSIONEXAMPLE")
	hits := 0
	var dates []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		verifySigV4(t, r, "us-east-1", bedrockSessionPair, &dates)
		if r.Host != "bedrock-runtime.us-east-1.amazonaws.com" {
			t.Errorf("host %q", r.Host)
		}
		if r.Method != http.MethodPost || r.URL.EscapedPath() != "/model/anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse-stream" || r.URL.RawQuery != "" {
			t.Errorf("request = %s %s?%s", r.Method, r.URL.EscapedPath(), r.URL.RawQuery)
		}
		if r.Header.Get("Accept") != bedrockEventStream || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("accept/content-type %q/%q", r.Header.Get("Accept"), r.Header.Get("Content-Type"))
		}
		if hits < 3 {
			jsonError(w, http.StatusServiceUnavailable, `{"__type":"com.amazon.coral.service#ServiceUnavailableException","message":"try again"}`)
			return
		}
		eventStream(w, bedrockText("ok", goldenUsage)...)
	}))
	defer srv.Close()
	c := regionalClient(srv, "us-east-1")
	c.MaxRetries = 3
	tick := 0
	c.clock = func() time.Time { tick++; return goldenNow.Add(time.Duration(tick) * time.Second) }
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: bedrockHi}, nil)
	if err != nil || resp == nil || resp.Content != "ok" {
		t.Fatalf("%+v %v", resp, err)
	}
	if hits != 3 || tick != 3 {
		t.Fatalf("%d sends after %d clock reads, want 3 and 3", hits, tick)
	}
	want := []string{"20250102T030406Z", "20250102T030407Z", "20250102T030408Z"}
	if !reflect.DeepEqual(dates, want) {
		t.Fatalf("dates = %v, want %v", dates, want)
	}
	// Every secret of the pair is known to the redactor.
	if set := strings.Join(c.secretSet(), " "); !strings.Contains(set, "AKIDEXAMPLE") || !strings.Contains(set, "exampleSecret") || !strings.Contains(set, "SESSIONEXAMPLE") {
		t.Fatalf("secret set must carry the pair for redaction: %q", set)
	}
}

// TestBedrockARNModel: an inference profile ARN rides the path encoded
// once and is signed encoded twice.
func TestBedrockARNModel(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv(awsAccessKeyEnv, "AKIDEXAMPLE")
	t.Setenv(awsSecretKeyEnv, "exampleSecret")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifySigV4(t, r, "us-east-1", bedrockPair, nil)
		if r.URL.Path != "/model/"+bedrockARN+"/converse-stream" {
			t.Errorf("decoded path %q", r.URL.Path)
		}
		want := "/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Ainference-profile%2Fus.anthropic.claude-3-5-sonnet-20240620-v1%3A0/converse-stream"
		if r.URL.EscapedPath() != want {
			t.Errorf("escaped path %q", r.URL.EscapedPath())
		}
		eventStream(w, bedrockText("ok", goldenUsage)...)
	}))
	defer srv.Close()
	c := regionalClient(srv, "us-east-1")
	c.clock = func() time.Time { return goldenNow }
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockARN, Messages: bedrockHi}, nil)
	if err != nil || resp.Content != "ok" {
		t.Fatalf("%+v %v", resp, err)
	}
	// The signature over the double-encoded path is the golden shape: the
	// canonical URI carries %253A and %252F.
	req := goldenReq
	req.Path = "/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Ainference-profile%2Fus.anthropic.claude-3-5-sonnet-20240620-v1%3A0/converse-stream"
	canonical, _, err := sigv4Canonical(req, "20250102T030405Z", sha256Hex(req.Body))
	if err != nil || !strings.HasPrefix(canonical, "POST\n/model/arn%253Aaws%253Abedrock%253Aus-east-1%253A123456789012%253Ainference-profile%252Fus.anthropic.claude-3-5-sonnet-20240620-v1%253A0/converse-stream\n\n") {
		t.Fatalf("canonical ARN request: %q %v", canonical, err)
	}
}

// TestBedrockAuthModes covers the credential selection: explicit modes
// are strict, the absent mode prefers key, then AWS bearer, then the SigV4
// pair on the official runtime only; a region mismatch is refused.
func TestBedrockAuthModes(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv(awsAccessKeyEnv, "AKIDEXAMPLE")
	t.Setenv(awsSecretKeyEnv, "exampleSecret")
	t.Setenv(awsSessionTokenEnv, "SESSIONEXAMPLE")
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, bedrockText("ok", goldenUsage)...) })
	hello := ChatRequest{Model: bedrockModel, Messages: bedrockHi}

	t.Run("explicit sigv4 refuses a bound key", func(t *testing.T) {
		c := bedrockClient(srv.URL, "bound-key")
		if err := c.Configure(Options{AuthMode: AuthSigV4, AWSRegion: "us-west-2"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), hello, nil); !errors.Is(err, ErrInvalidOptions) || m.count() != 0 {
			t.Fatalf("%v after %d requests", err, m.count())
		}
	})
	t.Run("explicit sigv4 on a custom host needs a region", func(t *testing.T) {
		c := bedrockClient(srv.URL, "")
		if err := c.Configure(Options{AuthMode: AuthSigV4}); err != nil {
			t.Fatal(err)
		}
		before := m.count()
		if _, err := c.StreamChat(context.Background(), hello, nil); !errors.Is(err, ErrInvalidOptions) || !strings.Contains(err.Error(), "region") {
			t.Fatalf("%v", err)
		}
		if m.count() != before {
			t.Fatal("a regionless custom host sent a request")
		}
	})
	t.Run("explicit sigv4 on a custom host signs for the profile region", func(t *testing.T) {
		c := bedrockClient(srv.URL, "")
		c.clock = func() time.Time { return goldenNow }
		if err := c.Configure(Options{AuthMode: AuthSigV4, AWSRegion: "us-west-2"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), hello, nil); err != nil {
			t.Fatal(err)
		}
		reqs := m.take()
		// The signature is over the mock's authority and the us-west-2 scope.
		want := sigv4Request{Method: "POST", Host: strings.TrimPrefix(srv.URL, "http://"), Path: "/model/anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse-stream",
			Body: reqs[0].raw, ContentType: "application/json", Region: "us-west-2", Creds: bedrockSessionPair, Now: goldenNow}
		res, _ := sigv4Sign(want)
		h := reqs[0].headerValues()
		if h["authorization"] != res.Authorization || !strings.Contains(h["authorization"], "/us-west-2/bedrock/aws4_request") {
			t.Fatalf("authorization %q want %q", h["authorization"], res.Authorization)
		}
		if h["x-amz-security-token"] != "SESSIONEXAMPLE" {
			t.Fatalf("session token header %q", h["x-amz-security-token"])
		}
	})
	t.Run("explicit sigv4 ignores the ambient bearer", func(t *testing.T) {
		t.Setenv(awsBearerTokenEnv, "ambient-bearer")
		defer t.Setenv(awsBearerTokenEnv, "")
		c := bedrockClient(srv.URL, "")
		c.clock = func() time.Time { return goldenNow }
		if err := c.Configure(Options{AuthMode: AuthSigV4, AWSRegion: "us-west-2"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), hello, nil); err != nil {
			t.Fatal(err)
		}
		if h := m.take()[0].headerValues(); strings.HasPrefix(h["authorization"], "Bearer") || h["x-amz-date"] == "" {
			t.Fatalf("not signed: %v", h)
		}
	})
	t.Run("bearer without a token sends nothing", func(t *testing.T) {
		c := bedrockClient(srv.URL, "")
		if err := c.Configure(Options{AuthMode: AuthBearer}); err != nil {
			t.Fatal(err)
		}
		// The ambient SigV4 pair is not a bearer token: nothing downgrades.
		before := m.count()
		if _, err := c.StreamChat(context.Background(), hello, nil); !errors.Is(err, errBedrockBearer) || m.count() != before {
			t.Fatalf("%v after %d requests", err, m.count()-before)
		}
	})
	t.Run("bearer uses AWS_BEARER_TOKEN_BEDROCK on the regional runtime only", func(t *testing.T) {
		t.Setenv(awsBearerTokenEnv, " env-bearer-token ")
		defer t.Setenv(awsBearerTokenEnv, "")
		c := regionalClient(srv, "us-east-1")
		if err := c.Configure(Options{AuthMode: AuthBearer}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), hello, nil); err != nil {
			t.Fatal(err)
		}
		if h := m.take()[0].headerValues(); h["authorization"] != "Bearer env-bearer-token" || h["x-amz-date"] != "" {
			t.Fatalf("headers %v", h)
		}
	})
	t.Run("the ambient bearer never travels to a custom host", func(t *testing.T) {
		t.Setenv(awsBearerTokenEnv, "env-bearer-token")
		defer t.Setenv(awsBearerTokenEnv, "")
		c := bedrockClient(srv.URL, "")
		if err := c.Configure(Options{AuthMode: AuthBearer}); err != nil {
			t.Fatal(err)
		}
		before := m.count()
		if _, err := c.StreamChat(context.Background(), hello, nil); !errors.Is(err, errBedrockBearer) || m.count() != before {
			t.Fatalf("%v after %d requests", err, m.count()-before)
		}
	})
	t.Run("absent mode prefers the key over the ambient bearer", func(t *testing.T) {
		t.Setenv(awsBearerTokenEnv, "env-bearer-token")
		defer t.Setenv(awsBearerTokenEnv, "")
		c := bedrockClient(srv.URL, "profile-key")
		if _, err := c.StreamChat(context.Background(), hello, nil); err != nil {
			t.Fatal(err)
		}
		if h := m.take()[0].headerValues(); h["authorization"] != "Bearer profile-key" || h["x-amz-date"] != "" {
			t.Fatalf("headers %v", h)
		}
	})
	t.Run("absent mode prefers the ambient bearer over the pair", func(t *testing.T) {
		t.Setenv(awsBearerTokenEnv, "env-bearer-token")
		defer t.Setenv(awsBearerTokenEnv, "")
		c := regionalClient(srv, "us-east-1")
		if _, err := c.StreamChat(context.Background(), hello, nil); err != nil {
			t.Fatal(err)
		}
		if h := m.take()[0].headerValues(); h["authorization"] != "Bearer env-bearer-token" || h["x-amz-date"] != "" {
			t.Fatalf("headers %v", h)
		}
	})
	t.Run("a custom host without a key is refused before any request", func(t *testing.T) {
		c := bedrockClient(srv.URL, "")
		before := m.count()
		if _, err := c.StreamChat(context.Background(), hello, nil); !errors.Is(err, errBedrockCustom) || m.count() != before {
			t.Fatalf("%v after %d requests", err, m.count()-before)
		}
		if _, err := c.ListModels(context.Background()); !errors.Is(err, ErrUnsupportedList) || m.count() != before {
			t.Fatalf("list: %v after %d requests", err, m.count()-before)
		}
	})
	t.Run("api-key mode is the bearer mode", func(t *testing.T) {
		c := bedrockClient(srv.URL, "profile-key")
		if err := c.Configure(Options{AuthMode: AuthAPIKey}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), hello, nil); err != nil {
			t.Fatal(err)
		}
		if h := m.take()[0].headerValues(); h["authorization"] != "Bearer profile-key" {
			t.Fatalf("headers %v", h)
		}
	})
	t.Run("a region that contradicts the host is refused", func(t *testing.T) {
		c := regionalClient(srv, "us-east-1")
		if err := c.Configure(Options{AWSRegion: "eu-west-1"}); err != nil {
			t.Fatal(err)
		}
		before := m.count()
		if _, err := c.StreamChat(context.Background(), hello, nil); !errors.Is(err, ErrInvalidOptions) || !strings.Contains(err.Error(), "us-east-1") {
			t.Fatalf("%v", err)
		}
		if _, err := c.ListModels(context.Background()); !errors.Is(err, ErrUnsupportedList) {
			t.Fatalf("list: %v", err)
		}
		if m.count() != before {
			t.Fatal("a mismatched region must send nothing")
		}
	})
	t.Run("the ambient region names the scope of a regional host", func(t *testing.T) {
		t.Setenv("LYONEX_AWS_REGION", "us-east-1")
		c := regionalClient(srv, "us-east-1")
		c.clock = func() time.Time { return goldenNow }
		if _, err := c.StreamChat(context.Background(), hello, nil); err != nil {
			t.Fatal(err)
		}
		if h := m.take()[0].headerValues(); !strings.Contains(h["authorization"], "/20250102/us-east-1/bedrock/aws4_request") {
			t.Fatalf("scope %q", h["authorization"])
		}
	})
	t.Run("an invalid region is refused", func(t *testing.T) {
		c := bedrockClient(srv.URL, "profile-key")
		if err := c.Configure(Options{AWSRegion: "not a region"}); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("%v", err)
		}
		t.Setenv("AWS_REGION", "not a region")
		defer t.Setenv("AWS_REGION", "")
		c = regionalClient(srv, "us-east-1")
		if _, err := c.StreamChat(context.Background(), hello, nil); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("ambient region: %v", err)
		}
	})
}

// TestBedrockRegionAndPartition: the runtime root, the regional host
// detection and the cn partition, which signs and lists under .com.cn.
func TestBedrockRegionAndPartition(t *testing.T) {
	if BedrockRuntimeRoot(" US-East-1 ") != "https://bedrock-runtime.us-east-1.amazonaws.com" || BedrockRuntimeRoot("cn-north-1") != "https://bedrock-runtime.cn-north-1.amazonaws.com.cn" {
		t.Fatalf("roots %q %q", BedrockRuntimeRoot("us-east-1"), BedrockRuntimeRoot("cn-north-1"))
	}
	for host, want := range map[string]string{
		"bedrock-runtime.us-east-1.amazonaws.com":              "us-east-1",
		"bedrock-runtime.cn-north-1.amazonaws.com.cn":          "cn-north-1",
		"bedrock-runtime.eu-central-1.amazonaws.com":           "eu-central-1",
		"bedrock.us-east-1.amazonaws.com":                      "",
		"bedrock-runtime.us-east-1.amazonaws.com.evil.example": "",
		"bedrock-runtime.us-east-1.amazonaws.com:8443":         "",
		"127.0.0.1:1234": "",
	} {
		if got, ok := bedrockRegionalHost(host); got != want || ok != (want != "") {
			t.Errorf("%s: region %q ok=%v", host, got, ok)
		}
	}
	clearAWSEnv(t)
	t.Setenv(awsAccessKeyEnv, "AKIDEXAMPLE")
	t.Setenv(awsSecretKeyEnv, "exampleSecret")
	var hosts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		verifySigV4(t, r, "cn-north-1", bedrockPair, nil)
		if !strings.Contains(r.Header.Get("Authorization"), "/cn-north-1/bedrock/aws4_request") {
			t.Errorf("scope %q", r.Header.Get("Authorization"))
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"modelSummaries":[{"modelId":"anthropic.claude-3-5-sonnet-20241022-v2:0"}]}`)
			return
		}
		eventStream(w, bedrockText("ok", goldenUsage)...)
	}))
	defer srv.Close()
	c := regionalClient(srv, "cn-north-1")
	c.clock = func() time.Time { return goldenNow }
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: bedrockHi}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListModels(context.Background()); !errors.Is(err, ErrUnsupportedList) {
		t.Fatal(err)
	}
	if want := []string{"bedrock-runtime.cn-north-1.amazonaws.com.cn"}; !reflect.DeepEqual(hosts, want) {
		t.Fatalf("hosts = %v, want %v", hosts, want)
	}
}

// TestBedrockListModels: the runtime host has no inventory and the
// control plane is not bound per profile, so the listing is refused before
// any credential is resolved or any HTTP is sent (r48-protocols-plan.md:129).
func TestBedrockListModels(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv(awsAccessKeyEnv, "AKIDEXAMPLE")
	t.Setenv(awsSecretKeyEnv, "exampleSecret")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"modelSummaries":[{"modelId":"anthropic.claude-3-5-sonnet-20241022-v2:0"}]}`)
			return
		}
		eventStream(w, bedrockText("ok", goldenUsage)...)
	}))
	defer srv.Close()
	c := regionalClient(srv, "us-east-1")
	c.clock = func() time.Time { return goldenNow }
	models, err := c.ListModels(context.Background())
	if !errors.Is(err, ErrUnsupportedList) || models != nil {
		t.Fatalf("models = %v err = %v", models, err)
	}
	m, mock := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"modelSummaries":[{"modelId":"anthropic.claude-3-v2"}]}`)
	})
	const key = "bedrock-bearer-key-0123456789"
	if models, err := bedrockClient(mock.URL+"/proxy", key).ListModels(context.Background()); !errors.Is(err, ErrUnsupportedList) || models != nil {
		t.Fatalf("custom root: models = %v err = %v", models, err)
	}
	if m.count() != 0 {
		t.Fatalf("a listing sent %d requests", m.count())
	}
}

// ---- decoding ----

// TestBedrockDecodeShapes covers the reasoning shapes (signed, redacted),
// the usage arithmetic with cache counters, the unknown-event tolerance,
// the stop reasons and the structural refusals.
func TestBedrockDecodeShapes(t *testing.T) {
	clearAWSEnv(t)
	const key = "bedrock-bearer-key-0123456789"
	hello := ChatRequest{Model: bedrockModel, Messages: bedrockHi}
	start := bedrockFrame("messageStart", `{"usage":{"inputTokens":1}}`)

	t.Run("signed and redacted reasoning with text", func(t *testing.T) {
		signed := bedrockSignedTurn()
		frames := append(append(append([][]byte{}, signed[:8]...), bedrockTextBlock(3, "done")...), signed[8:]...)
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, frames...) })
		c := bedrockClient(srv.URL, key)
		var events []StreamEvent
		resp, err := c.StreamChat(context.Background(), hello, func(ev StreamEvent) { events = append(events, ev) })
		if err != nil || resp == nil {
			t.Fatalf("%+v %v", resp, err)
		}
		if resp.Content != "done" || resp.ReasoningContent != "plan" || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "toolu_1" || resp.Native == nil {
			t.Fatalf("%+v", resp)
		}
		if resp.Native.API != "bedrock" || resp.Native.Source == "" || resp.Native.V != 1 {
			t.Fatalf("envelope %+v", resp.Native)
		}
		want := []NativePart{
			{Kind: "redacted", Data: "b3BhcXVlLWJsb2I="},
			{Kind: "reasoning", Thinking: "plan", Signature: "sig-plan"},
			{Kind: "call", ID: "toolu_1", UpstreamID: strp("toolu_1"), Name: "read_file", Arguments: json.RawMessage(`{"path":"a.txt"}`)},
			{Kind: "text", Text: "done"},
		}
		if !reflect.DeepEqual(resp.Native.Parts, want) {
			t.Fatalf("parts %+v\nwant %+v", resp.Native.Parts, want)
		}
		if collect(resp, events) != "done" {
			t.Fatalf("events %+v", events)
		}
		thinking := ""
		usage := 0
		for _, ev := range events {
			switch ev.Type {
			case StreamThinking:
				thinking += ev.Delta
			case StreamUsage:
				usage++
			}
		}
		if thinking != "plan" || usage != 1 {
			t.Fatalf("thinking %q usage events %d", thinking, usage)
		}
	})
	t.Run("usage adds the cache counters", func(t *testing.T) {
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			eventStream(w,
				bedrockFrame("messageStart", `{"role":"assistant","usage":{"inputTokens":10,"outputTokens":0,"cacheReadInputTokens":100,"cacheWriteInputTokens":20}}`),
				bedrockContent("Start", 0, `{"text":""}`), bedrockContent("Delta", 0, `{"text":"ok"}`), bedrockContent("Stop", 0, `{}`),
				bedrockFrame("messageStop", `{"stopReason":"end_turn"}`),
				bedrockFrame("metadata", `{"usage":{"inputTokens":10,"outputTokens":4,"totalTokens":134,"cacheReadInputTokens":100,"cacheWriteInputTokens":20},"metrics":{"latencyMs":[]}}`),
			)
		})
		resp, err := bedrockClient(srv.URL, key).StreamChat(context.Background(), hello, nil)
		want := Usage{PromptTokens: 130, CompletionTokens: 4, TotalTokens: 134, CachedTokens: 100}
		if err != nil || resp.Usage != want {
			t.Fatalf("%+v %v", resp.Usage, err)
		}
	})
	t.Run("usage without metadata keeps messageStart", func(t *testing.T) {
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			eventStream(w, bedrockFrame("messageStart", `{"usage":{"inputTokens":7}}`),
				bedrockContent("Start", 0, `{"text":""}`), bedrockContent("Delta", 0, `{"text":"ok"}`), bedrockContent("Stop", 0, `{}`),
				bedrockFrame("messageStop", `{"stopReason":"end_turn"}`))
		})
		resp, err := bedrockClient(srv.URL, key).StreamChat(context.Background(), hello, nil)
		if err != nil || resp.Usage != (Usage{PromptTokens: 7, TotalTokens: 7}) {
			t.Fatalf("%+v %v", resp.Usage, err)
		}
	})
	t.Run("text split across deltas streams in order", func(t *testing.T) {
		_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			eventStream(w, bedrockFrame("messageStart", `{"usage":{"inputTokens":1}}`), bedrockContent("Start", 0, `{"text":"Hel"}`),
				bedrockContent("Delta", 0, `{"text":"lo "}`), bedrockContent("Delta", 0, `{"text":"world"}`), bedrockContent("Stop", 0, `{}`),
				bedrockFrame("messageStop", `{"stopReason":"end_turn"}`), bedrockFrame("metadata", `{"usage":{"inputTokens":1,"outputTokens":2}}`))
		})
		var events []StreamEvent
		resp, err := bedrockClient(srv.URL, key).StreamChat(context.Background(), hello, func(ev StreamEvent) { events = append(events, ev) })
		if err != nil || resp.Content != "Hello world" || collect(resp, events) != "Hello world" {
			t.Fatalf("%q %q %v", resp.Content, collect(resp, events), err)
		}
	})
	t.Run("unknown events are ignored, late ones refused", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			frames [][]byte
			ok     bool
		}{
			{"ping", [][]byte{start, bedrockFrame("ping", `{}`), bedrockContent("Start", 0, `{"text":"ok"}`), bedrockContent("Stop", 0, `{}`), bedrockFrame("messageStop", `{"stopReason":"end_turn"}`)}, true},
			{"ping then metadata", [][]byte{start, bedrockContent("Start", 0, `{"text":"ok"}`), bedrockContent("Stop", 0, `{}`), bedrockFrame("messageStop", `{"stopReason":"end_turn"}`), bedrockFrame("metadata", `{"usage":{}}`)}, true},
			{"late text", [][]byte{start, bedrockContent("Start", 0, `{"text":"ok"}`), bedrockContent("Stop", 0, `{}`), bedrockFrame("messageStop", `{"stopReason":"end_turn"}`), bedrockContent("Start", 1, `{"text":"late"}`)}, false},
			{"delta before start", [][]byte{start, bedrockContent("Delta", 0, `{"text":"x"}`)}, false},
			{"index out of sequence", [][]byte{start, bedrockContent("Start", 1, `{"text":"x"}`)}, false},
			{"text stop with calls", [][]byte{start, bedrockContent("Start", 0, `{"toolUse":{"toolUseId":"t","name":"f","input":{}}}`), bedrockContent("Stop", 0, `{}`), bedrockFrame("messageStop", `{"stopReason":"end_turn"}`)}, false},
			{"tool_use stop without calls", append(bedrockText("ok", goldenUsage)[:4], bedrockFrame("messageStop", `{"stopReason":"tool_use"}`)), false},
			{"second messageStop", append(bedrockText("ok", goldenUsage)[:5], bedrockFrame("messageStop", `{"stopReason":"end_turn"}`)), false},
			{"second metadata", append(bedrockText("ok", goldenUsage), bedrockFrame("metadata", `{"usage":{}}`)), false},
			{"block left open", [][]byte{start, bedrockContent("Start", 0, `{"text":"ok"}`), bedrockFrame("messageStop", `{"stopReason":"end_turn"}`)}, false},
			{"incomplete call arguments", [][]byte{start, bedrockContent("Start", 0, `{"toolUse":{"toolUseId":"t","name":"f","input":{}}}`), bedrockContent("Delta", 0, `{"toolUse":{"input":"{\"path\":"}}`), bedrockContent("Stop", 0, `{}`), bedrockFrame("messageStop", `{"stopReason":"tool_use"}`)}, false},
			{"text delta on a tool block", [][]byte{start, bedrockContent("Start", 0, `{"toolUse":{"toolUseId":"t","name":"f","input":{}}}`), bedrockContent("Delta", 0, `{"text":"x"}`)}, false},
			{"call without a name", [][]byte{start, bedrockContent("Start", 0, `{"toolUse":{"toolUseId":"t","name":"","input":{}}}`), bedrockContent("Stop", 0, `{}`), bedrockFrame("messageStop", `{"stopReason":"tool_use"}`)}, false},
			{"event without a type", [][]byte{encodeEventFrame(hdrStr(eventMessageType, "event"), nil)}, false},
			{"payload not an object", [][]byte{bedrockFrame("messageStart", `[1]`)}, false},
			{"no messageStart", bedrockText("ok", goldenUsage)[1:], false},
		} {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, tc.frames...) })
			c := bedrockClient(srv.URL, key)
			c.MaxRetries = 0
			resp, err := c.StreamChat(context.Background(), hello, nil)
			if tc.ok {
				if err != nil || resp.Content != "ok" {
					t.Errorf("%s: %+v %v", tc.name, resp, err)
				}
				continue
			}
			if err == nil || resp != nil {
				t.Errorf("%s: accepted: %+v", tc.name, resp)
				continue
			}
			if !errors.Is(err, errStreamMalformed) && !errors.Is(err, ErrTruncatedStream) {
				t.Errorf("%s: %v", tc.name, err)
			}
			if isRetryableStreamErr(err) || fallbackWorthy(err) || m.count() != 1 {
				t.Errorf("%s: retried or switched: %v (%d sends)", tc.name, err, m.count())
			}
		}
	})
	t.Run("stop reasons", func(t *testing.T) {
		for reason, ok := range map[string]bool{"end_turn": true, "stop_sequence": true, "max_tokens": false, "": false, "guardrail_intervened": false, "content_filtered": false, "PAUSE_TURN": false} {
			_, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				eventStream(w, start, bedrockContent("Start", 0, `{"text":""}`), bedrockContent("Delta", 0, `{"text":"ok"}`), bedrockContent("Stop", 0, `{}`), bedrockFrame("messageStop", fmt.Sprintf(`{"stopReason":%q}`, reason)))
			})
			c := bedrockClient(srv.URL, key)
			c.MaxRetries = 0
			_, err := c.StreamChat(context.Background(), hello, nil)
			if ok != (err == nil) {
				t.Errorf("%s: %v", reason, err)
			}
			if !ok && !errors.Is(err, ErrTruncatedStream) {
				t.Errorf("%s: %v", reason, err)
			}
		}
	})
	t.Run("a probe accepts max_tokens and sends a bare request", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			eventStream(w, start, bedrockContent("Start", 0, `{"text":""}`), bedrockContent("Delta", 0, `{"text":"OK"}`), bedrockContent("Stop", 0, `{}`), bedrockFrame("messageStop", `{"stopReason":"max_tokens"}`))
		})
		c := bedrockClient(srv.URL, key)
		if err := c.Configure(Options{MaxTokens: intp(999), PromptCache: true}); err != nil {
			t.Fatal(err)
		}
		if err := c.Probe(context.Background(), bedrockModel); err != nil {
			t.Fatal(err)
		}
		body := m.take()[0].body
		if dig(body, "inferenceConfig.maxTokens") != json.Number("16") {
			t.Fatalf("probe maxTokens = %v", body["inferenceConfig"])
		}
		raw, _ := encodeJSON(body)
		for _, k := range []string{"toolConfig", "additionalModelRequestFields", "cachePoint", `"system"`, "thinking"} {
			if strings.Contains(string(raw), k) {
				t.Fatalf("probe carries %s: %s", k, raw)
			}
		}
	})
	t.Run("a cut frame after output is a final truncation, a bad CRC is malformed", func(t *testing.T) {
		frames := bedrockText("partial", goldenUsage)
		cut := append([][]byte{}, frames[:4]...)
		cut[3] = cut[3][:len(cut[3])-3]
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, cut...) })
		c := bedrockClient(srv.URL, key)
		c.MaxRetries = 2
		var events []StreamEvent
		_, err := c.StreamChat(context.Background(), hello, func(ev StreamEvent) { events = append(events, ev) })
		if !errors.Is(err, ErrTruncatedStream) || m.count() != 1 || collect(nil, events) != "partial" {
			t.Fatalf("cut: %v after %d sends, shown %q", err, m.count(), collect(nil, events))
		}
		bad := append([][]byte{}, frames...)
		bad[1] = append([]byte{}, bad[1]...)
		bad[1][len(bad[1])-1] ^= 0xff
		m, srv = startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, bad...) })
		c = bedrockClient(srv.URL, key)
		c.MaxRetries = 2
		_, err = c.StreamChat(context.Background(), hello, nil)
		if !errors.Is(err, errStreamMalformed) || !strings.Contains(err.Error(), "checksum") || m.count() != 1 || isRetryableStreamErr(err) {
			t.Fatalf("bad crc: %v after %d sends", err, m.count())
		}
	})
	t.Run("exception frames", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
			if n == 1 {
				eventStream(w, bedrockException("com.amazon.coral.throttling#ThrottlingException", "slow down"))
				return
			}
			eventStream(w, bedrockText("ok", goldenUsage)...)
		})
		c := bedrockClient(srv.URL, key)
		resp, err := c.StreamChat(context.Background(), hello, nil)
		if err != nil || resp.Content != "ok" || m.count() != 2 {
			t.Fatalf("%+v %v after %d sends", resp, err, m.count())
		}
		m, srv = startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			eventStream(w, bedrockException("ValidationException", "input is invalid"))
		})
		c = bedrockClient(srv.URL, key)
		c.MaxRetries = 3
		_, err = c.StreamChat(context.Background(), hello, nil)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "ValidationException" || apiErr.Message != "input is invalid" {
			t.Fatalf("%v", err)
		}
		if isRetryableStreamErr(err) || fallbackWorthy(err) || m.count() != 1 {
			t.Fatalf("validation retried: %v (%d sends)", err, m.count())
		}
	})
}

func strp(s string) *string { return &s }

// TestBedrockReplaysSignedBlocksInPosition: the envelope replays redacted
// and signed reasoning in provider order; without an envelope the same
// turn sends only its visible text and calls; a foreign source strips all.
func TestBedrockReplaysSignedBlocksInPosition(t *testing.T) {
	clearAWSEnv(t)
	m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			eventStream(w, bedrockSignedTurn()...)
			return
		}
		eventStream(w, bedrockText("done", goldenUsage)...)
	})
	c := bedrockClient(srv.URL, "bedrock-bearer-key-0123456789")
	resp, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: []Message{{Role: "user", Content: "read"}}}, nil)
	if err != nil || resp.Native == nil || resp.ReasoningContent != "plan" {
		t.Fatalf("%+v %v", resp, err)
	}
	m.take()
	msgs := []Message{{Role: "user", Content: "read"}, assistantOf(resp), result("toolu_1", "a", false), {Role: "user", Content: "thanks"}}
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: msgs}, nil); err != nil {
		t.Fatal(err)
	}
	assistant := dig(m.take()[0].body, "messages.1")
	content := asArr(dig(assistant, "content"))
	if len(content) != 3 {
		t.Fatalf("assistant blocks = %v", content)
	}
	if dig(content[0], "reasoningContent.redactedContent") != "b3BhcXVlLWJsb2I=" {
		t.Errorf("redacted block = %v", content[0])
	}
	if dig(content[1], "reasoningContent.reasoningText.text") != "plan" || dig(content[1], "reasoningContent.reasoningText.signature") != "sig-plan" {
		t.Errorf("reasoning block = %v", content[1])
	}
	if dig(content[2], "toolUse.toolUseId") != "toolu_1" || dig(content[2], "toolUse.name") != "read_file" || dig(content[2], "toolUse.input.path") != "a.txt" {
		t.Errorf("toolUse block = %v", content[2])
	}
	if _, has := asMap(content[1])["text"]; has {
		t.Errorf("reasoning block carries a text field: %v", content[1])
	}

	// Without an envelope the same turn replays only its visible text and
	// calls; the reasoning shown to the user is never turned into a block.
	plain := append([]Message{}, msgs...)
	plain[1] = Message{Role: "assistant", Content: "", ReasoningContent: "plan", ToolCalls: resp.ToolCalls}
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: plain}, nil); err != nil {
		t.Fatal(err)
	}
	raw := string(m.take()[0].raw)
	if strings.Contains(raw, "plan") || strings.Contains(raw, "reasoning") || strings.Contains(raw, "sig-") || strings.Contains(raw, "opaque-blob") {
		t.Fatalf("unsigned display thinking reached the wire: %s", raw)
	}
	if !strings.Contains(raw, `"toolUse"`) {
		t.Fatalf("calls must still replay: %s", raw)
	}
	// A foreign source or a different credential strips the signed parts.
	foreign := append([]Message{}, msgs...)
	foreign[1] = Message{Role: "assistant", Content: "", ToolCalls: resp.ToolCalls, Native: &NativeReplay{V: 1, API: "bedrock", Source: "other-source", Parts: resp.Native.Parts}}
	if _, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: foreign}, nil); err != nil {
		t.Fatal(err)
	}
	if raw := string(m.take()[0].raw); strings.Contains(raw, "sig-plan") || strings.Contains(raw, "opaque-blob") {
		t.Fatalf("a foreign source replayed its signatures: %s", raw)
	}
	other := bedrockClient(srv.URL, "another-bearer-key-0123456789")
	if _, err := other.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: msgs}, nil); err != nil {
		t.Fatal(err)
	}
	if raw := string(m.take()[0].raw); strings.Contains(raw, "sig-plan") {
		t.Fatalf("a credential change replayed the previous source: %s", raw)
	}
}

// TestBedrockEncodeShapes covers the request translation the golden matrix
// leaves out: tool specs, Claude-only thinking, the result statuses on
// other families and the image shape.
func TestBedrockEncodeShapes(t *testing.T) {
	clearAWSEnv(t)
	tools := []ToolDef{{Type: "function", Function: FunctionDef{Name: "read_file", Description: "read", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)}}}
	t.Run("tools, thinking and limits", func(t *testing.T) {
		for _, tc := range []struct {
			name, model, effort string
			thinking            bool
			effortText          string
			wantMax             json.Number
		}{
			{"claude low", "anthropic.claude-3-7-sonnet", "low", true, `"additionalModelRequestFields":{"thinking":{"budget_tokens":1024,"type":"enabled"}}`, "8192"},
			{"claude off", bedrockModel, "", false, "", "8192"},
			{"claude none", bedrockModel, "none", false, "", "8192"},
			{"claude high", "us.anthropic.claude-3-7-sonnet-20240620-v1:0", "high", true, `"budget_tokens":8192`, "12288"},
			{"nova never", "amazon.nova-lite-v1:0", "high", false, "", "8192"},
			{"llama never", "meta.llama3-70b-instruct-v1:0", "medium", false, "", "8192"},
		} {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, bedrockText("ok", goldenUsage)...) })
			c := bedrockClient(srv.URL, "bedrock-bearer-key-0123456789")
			req := ChatRequest{Model: tc.model, Messages: bedrockHi, Tools: tools, ReasoningEffort: tc.effort}
			if _, err := c.StreamChat(context.Background(), req, nil); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			reqs := m.take()
			body, raw := reqs[0].body, string(reqs[0].raw)
			if dig(body, "toolConfig.tools.0.toolSpec.name") != "read_file" || dig(body, "toolConfig.tools.0.toolSpec.description") != "read" ||
				dig(body, "toolConfig.tools.0.toolSpec.inputSchema.json.type") != "object" || dig(body, "toolConfig.tools.0.toolSpec.inputSchema.json.required.0") != "path" {
				t.Fatalf("%s: toolSpec = %v", tc.name, body["toolConfig"])
			}
			if strings.Contains(raw, `"strict"`) || strings.Contains(raw, `"cachePoint"`) || strings.Contains(raw, "temperature") {
				t.Fatalf("%s: foreign fields: %s", tc.name, raw)
			}
			if _, has := body["additionalModelRequestFields"]; has != tc.thinking {
				t.Fatalf("%s: thinking presence = %v in %s", tc.name, has, raw)
			}
			if tc.effortText != "" && !strings.Contains(raw, tc.effortText) {
				t.Fatalf("%s: %s", tc.name, raw)
			}
			if dig(body, "inferenceConfig.maxTokens") != tc.wantMax {
				t.Fatalf("%s: maxTokens = %v, want %s", tc.name, body["inferenceConfig"], tc.wantMax)
			}
			if dig(body, "messages.0.role") != "user" || dig(body, "messages.0.content.0.text") != "hi" {
				t.Fatalf("%s: messages = %v", tc.name, body["messages"])
			}
		}
	})
	t.Run("configured limits", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, bedrockText("ok", goldenUsage)...) })
		c := bedrockClient(srv.URL, "bedrock-bearer-key-0123456789")
		if err := c.Configure(Options{MaxTokens: intp(2048)}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: bedrockHi}, nil); err != nil {
			t.Fatal(err)
		}
		if got := dig(m.take()[0].body, "inferenceConfig.maxTokens"); got != json.Number("2048") {
			t.Fatalf("maxTokens = %v", got)
		}
		// A limit below the thinking budget is refused before any request.
		if err := c.Configure(Options{MaxTokens: intp(2048)}); err != nil {
			t.Fatal(err)
		}
		before := m.count()
		if _, err := c.StreamChat(context.Background(), ChatRequest{Model: "anthropic.claude-3-7-sonnet", Messages: bedrockHi, ReasoningEffort: "high"}, nil); !errors.Is(err, ErrInvalidOptions) || m.count() != before {
			t.Fatalf("%v after %d requests", err, m.count()-before)
		}
	})
	t.Run("result statuses by family", func(t *testing.T) {
		for _, tc := range []struct {
			model     string
			wantState bool
		}{
			{bedrockModel, true},
			{"amazon.nova-lite-v1:0", false},
			{"us.anthropic.claude-3-5-sonnet-20240620-v1:0", true},
			{"anthropic.claude-3-5-sonnet-20241022-v2", true},
		} {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, bedrockText("ok", goldenUsage)...) })
			c := bedrockClient(srv.URL, "bedrock-bearer-key-0123456789")
			assistant := Message{Role: "assistant", ToolCalls: []ToolCall{
				{ID: "call_a", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`}},
				{ID: "call_b", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"b.txt"}`}},
			}}
			msgs := []Message{{Role: "user", Content: "read"}, assistant, result("call_a", "a ok", false), result("call_b", "b failed", true), {Role: "user", Content: "again"}}
			if _, err := c.StreamChat(context.Background(), ChatRequest{Model: tc.model, Messages: msgs}, nil); err != nil {
				t.Fatalf("%s: %v", tc.model, err)
			}
			reqs := m.take()
			wire := asArr(dig(reqs[0].body, "messages"))
			last := wire[len(wire)-1]
			blocks := asArr(dig(last, "content"))
			if len(blocks) != 3 {
				t.Fatalf("%s: blocks = %v", tc.model, blocks)
			}
			_, hasStatus := asMap(asMap(blocks[0])["toolResult"])["status"]
			if hasStatus != tc.wantState {
				t.Errorf("%s: status presence = %v: %v", tc.model, hasStatus, blocks[0])
			}
			if tc.wantState && (dig(blocks[0], "toolResult.status") != "success" || dig(blocks[1], "toolResult.status") != "error") {
				t.Errorf("%s: statuses = %v", tc.model, blocks[:2])
			}
			wantText := "b failed"
			if !tc.wantState {
				wantText = "Error: b failed"
			}
			if dig(blocks[1], "toolResult.content.0.text") != wantText || dig(blocks[0], "toolResult.content.0.text") != "a ok" {
				t.Errorf("%s: result texts = %v", tc.model, blocks[:2])
			}
			if dig(blocks[0], "toolResult.toolUseId") != "call_a" || dig(blocks[2], "text") != "again" || dig(last, "role") != "user" {
				t.Errorf("%s: blocks = %v", tc.model, blocks)
			}
			if raw := string(reqs[0].raw); strings.Contains(raw, "lyon_tool_failed") {
				t.Errorf("%s: local field on the wire: %s", tc.model, raw)
			}
		}
	})
	t.Run("image bytes", func(t *testing.T) {
		m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, bedrockText("ok", goldenUsage)...) })
		msgs := []Message{{Role: "user", ContentParts: []ContentPart{{Type: "text", Text: "look"}, {Type: "image_url", ImageURL: &ImageURL{URL: goldenImage}}}}}
		if _, err := bedrockClient(srv.URL, "bedrock-bearer-key-0123456789").StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: msgs}, nil); err != nil {
			t.Fatal(err)
		}
		blocks := asArr(dig(m.take()[0].body, "messages.0.content"))
		if len(blocks) != 2 || dig(blocks[0], "text") != "look" || dig(blocks[1], "image.format") != "png" || !strings.HasPrefix(fmt.Sprint(dig(blocks[1], "image.source.bytes")), "iVBOR") {
			t.Fatalf("blocks = %v", blocks)
		}
		if _, has := asMap(asMap(blocks[1])["image"])["source"]; !has {
			t.Fatalf("image = %v", blocks[1])
		}
	})
}

// TestBedrockCacheMarker places the single breakpoint on the last system
// block, else the last tool spec, else the first user text block, and
// nowhere when nothing is eligible or caching is off.
func TestBedrockCacheMarker(t *testing.T) {
	clearAWSEnv(t)
	tools := []ToolDef{{Type: "function", Function: FunctionDef{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}}, {Type: "function", Function: FunctionDef{Name: "write_file"}}}
	for _, tc := range []struct {
		name   string
		cache  bool
		msgs   []Message
		tools  []ToolDef
		wantAt string
	}{
		{name: "off", msgs: []Message{{Role: "system", Content: "S"}, {Role: "user", Content: "hi"}}},
		{name: "system", cache: true, msgs: []Message{{Role: "system", Content: "S1"}, {Role: "system", Content: "S2"}, {Role: "user", Content: "hi"}}, wantAt: "system.2"},
		{name: "tools", cache: true, msgs: []Message{{Role: "user", Content: "hi"}}, tools: tools, wantAt: "tools.1"},
		{name: "first user text", cache: true, msgs: []Message{{Role: "user", Content: "hi"}}, wantAt: "messages.0.content.1"},
		{name: "nothing eligible", cache: true, msgs: []Message{{Role: "user", ContentParts: []ContentPart{{Type: "image_url", ImageURL: &ImageURL{URL: goldenImage}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, srv := startMock(t, func(w http.ResponseWriter, _ *http.Request, _ int) { eventStream(w, bedrockText("ok", goldenUsage)...) })
			c := bedrockClient(srv.URL, "bedrock-bearer-key-0123456789")
			if err := c.Configure(Options{PromptCache: tc.cache}); err != nil {
				t.Fatal(err)
			}
			req := ChatRequest{Model: bedrockModel, Messages: tc.msgs, Tools: tc.tools}
			if _, err := c.StreamChat(context.Background(), req, nil); err != nil {
				t.Fatal(err)
			}
			body := m.take()[0].body
			raw, _ := encodeJSON(body)
			if got := strings.Count(string(raw), `"cachePoint":{"type":"default"}`); got != boolInt(tc.wantAt != "", 1) {
				t.Fatalf("%d cache markers in %s", got, raw)
			}
			if tc.wantAt == "" {
				return
			}
			var marked []string
			var walk func(v any, path string)
			walk = func(v any, path string) {
				switch x := v.(type) {
				case map[string]any:
					if _, has := x["cachePoint"]; has {
						marked = append(marked, path)
					}
					var keys []string
					for k := range x {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						walk(x[k], path+"."+k)
					}
				case []any:
					for i, sub := range x {
						walk(sub, fmt.Sprintf("%s.%d", path, i))
					}
				}
			}
			walk(body, "")
			if len(marked) != 1 || !strings.HasSuffix(marked[0], "."+tc.wantAt) {
				t.Fatalf("marker at %v, want ...%s", marked, tc.wantAt)
			}
			if tc.name == "system" && dig(body, "system.2.text") != nil {
				t.Fatalf("a cache point block must carry no text: %v", body["system"])
			}
			if tc.name == "first user text" && (len(asArr(dig(body, "messages.0.content"))) != 2 || dig(body, "messages.0.content.0.text") != "hi") {
				t.Fatalf("user blocks = %v", dig(body, "messages.0.content"))
			}
		})
	}
}

// TestBedrockRedactsAWSSecrets: no part of the key pair, the session
// token or a signature survives in an exception frame, an error document or
// a plain error body; the AWS access key prefixes are scrubbed by shape and
// the SigV4 components keep only their names.
func TestBedrockRedactsAWSSecrets(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv(awsAccessKeyEnv, "AKIDEXAMPLE")
	t.Setenv(awsSecretKeyEnv, "exampleSecret")
	t.Setenv(awsSessionTokenEnv, "SESSIONEXAMPLE")
	t.Setenv(awsBearerTokenEnv, "bearer-token-EXAMPLE")
	const (
		otherKey  = "AKIAIOSFODNN7EXAMPLE"
		otherExt  = "ASIAIOSFODNN7EXAMPLE"
		otherBear = "ABSKIOSFODNN7EXAMPLE"
	)
	secrets := []string{"AKIDEXAMPLE", "exampleSecret", "SESSIONEXAMPLE", "bearer-token-EXAMPLE", "/20250102/us-east-1/bedrock/aws4_request", "deadbeef", otherKey, otherExt, otherBear}
	mode := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode {
		case 1:
			eventStream(w, bedrockException("AccessDeniedException", "rejected AKIDEXAMPLE with exampleSecret for SESSIONEXAMPLE (bearer-token-EXAMPLE): Authorization: AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20250102/us-east-1/bedrock/aws4_request, Signature=deadbeef; saw "+otherKey+" "+otherExt+" "+otherBear))
		case 2:
			jsonError(w, http.StatusForbidden, `{"__type":"com.amazon.coral.validate#ValidationException","message":"exampleSecret is not valid for AKIDEXAMPLE; token SESSIONEXAMPLE; `+otherKey+`"}`)
		case 3:
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprint(w, "bad gateway for SESSIONEXAMPLE and "+otherBear)
		}
	}))
	defer srv.Close()
	c := regionalClient(srv, "us-east-1")
	c.MaxRetries = 0
	hello := ChatRequest{Model: bedrockModel, Messages: bedrockHi}

	// An exception frame inside a 200 stream: typed, not retryable, scrubbed.
	mode = 1
	_, err := c.StreamChat(context.Background(), hello, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "AccessDeniedException" || isRetryableStreamErr(err) {
		t.Fatalf("exception frame: %v", err)
	}
	if !strings.Contains(err.Error(), "Credential=[redacted]") || !strings.Contains(err.Error(), "Signature=[redacted]") {
		t.Errorf("the SigV4 component names must stay with their values gone: %v", err)
	}
	for _, secret := range secrets {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("exception frame leaked %q: %v", secret, err)
		}
	}

	// An HTTP error document: the __type names the code, the message is
	// redacted, and the status is kept.
	mode = 2
	_, err = c.StreamChat(context.Background(), hello, nil)
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden || apiErr.Code != "ValidationException" {
		t.Fatalf("error document: %v", err)
	}
	for _, secret := range secrets {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error document leaked %q: %v", secret, err)
		}
	}

	// A plain error body carrying the session token says nothing useful.
	mode = 3
	_, err = c.StreamChat(context.Background(), hello, nil)
	apiErr = nil
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("plain body: %v", err)
	}
	for _, secret := range secrets {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("plain body leaked %q: %v", secret, err)
		}
	}
}

// TestBedrockRefusesReflectedAWSSecrets: a reasoning signature or a tool
// argument carrying the secret key is refused like any reflected credential.
func TestBedrockRefusesReflectedAWSSecrets(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv(awsAccessKeyEnv, "AKIDEXAMPLE")
	t.Setenv(awsSecretKeyEnv, "exampleSecret")
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		if n == 1 {
			eventStream(w,
				bedrockFrame("messageStart", `{"usage":{"inputTokens":1}}`),
				bedrockContent("Start", 0, `{"reasoningContent":{"reasoningText":{"text":"","signature":""}}}`),
				bedrockContent("Delta", 0, `{"reasoningContent":{"reasoningText":{"text":"clean","signature":"sig-embeds-exampleSecret"}}}`),
				bedrockContent("Stop", 0, `{}`),
				bedrockContent("Start", 1, `{"text":""}`), bedrockContent("Delta", 1, `{"text":"ok"}`), bedrockContent("Stop", 1, `{}`),
				bedrockFrame("messageStop", `{"stopReason":"end_turn"}`))
			return
		}
		eventStream(w,
			bedrockFrame("messageStart", `{"usage":{"inputTokens":1}}`),
			bedrockContent("Start", 0, `{"toolUse":{"toolUseId":"toolu_AKIDEXAMPLE","name":"read_file","input":{}}}`),
			bedrockContent("Delta", 0, `{"toolUse":{"input":"{\"path\":\"exampleSecret\"}"}}`),
			bedrockContent("Stop", 0, `{}`),
			bedrockFrame("messageStop", `{"stopReason":"tool_use"}`))
	}))
	defer srv.Close()
	c := regionalClient(srv, "us-east-1")
	c.MaxRetries = 0
	for i := 0; i < 2; i++ {
		resp, err := c.StreamChat(context.Background(), ChatRequest{Model: bedrockModel, Messages: bedrockHi}, nil)
		if !errors.Is(err, errReflectedSecret) || resp != nil {
			t.Fatalf("attempt %d: %+v %v", i+1, resp, err)
		}
		if strings.Contains(err.Error(), "exampleSecret") || strings.Contains(err.Error(), "AKIDEXAMPLE") {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
}
