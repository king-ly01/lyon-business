package model

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The golden vector of the blueprint: one Converse Stream request over a
// model ID that carries a colon, signed with a session token. Every value is
// frozen; the signer must reproduce all of them from the inputs alone.
var (
	goldenCreds = awsCredentials{AccessKey: "AKIDEXAMPLE", SecretKey: "exampleSecret", Session: "SESSIONEXAMPLE"}
	goldenNow   = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	goldenBody  = []byte(`{"messages":[]}`)
	goldenReq   = sigv4Request{
		Method:      "POST",
		Host:        "bedrock-runtime.us-east-1.amazonaws.com",
		Path:        "/model/vendor.test-v1%3A0/converse-stream",
		Body:        goldenBody,
		ContentType: "application/json",
		Region:      "us-east-1",
		Creds:       goldenCreds,
		Now:         goldenNow,
	}

	goldenPayloadHash   = "5e4ce7b36ba37b78a5d5f9fd08e6b7b54ba6879d651aa46ec9e1d6fa24ebe30a"
	goldenCanonicalHash = "4fdd7683ddf21626bd8793cd43abe59313e06e810eb6aef2065b83099e408fdf"
	goldenSignature     = "aa0c6340d3fac69a354fcdacda041a46fa6b587f7c93118ff70f2c40c3ffd711"
	goldenAuthorization = "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20250102/us-east-1/bedrock/aws4_request, " +
		"SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date;x-amz-security-token, " +
		"Signature=" + goldenSignature
)

func TestSigV4GoldenVector(t *testing.T) {
	res, err := sigv4Sign(goldenReq)
	if err != nil {
		t.Fatal(err)
	}
	if res.ContentSHA256 != goldenPayloadHash {
		t.Errorf("payload hash %s", res.ContentSHA256)
	}
	if res.AmzDate != "20250102T030405Z" {
		t.Errorf("amz date %q", res.AmzDate)
	}
	if res.SecurityToken != "SESSIONEXAMPLE" {
		t.Errorf("security token %q", res.SecurityToken)
	}
	if res.Signature != goldenSignature {
		t.Errorf("signature %s", res.Signature)
	}
	if res.Authorization != goldenAuthorization {
		t.Errorf("authorization %q", res.Authorization)
	}

	// The canonical request is itself reproducible: the colon the URL
	// carries as %3A is signed as %253A.
	canonical, signed, err := sigv4Canonical(goldenReq, "20250102T030405Z", goldenPayloadHash)
	if err != nil {
		t.Fatal(err)
	}
	if got := sha256Hex([]byte(canonical)); got != goldenCanonicalHash {
		t.Errorf("canonical hash %s for\n%s", got, canonical)
	}
	want := "POST\n" +
		"/model/vendor.test-v1%253A0/converse-stream\n" +
		"\n" +
		"content-type:application/json\n" +
		"host:bedrock-runtime.us-east-1.amazonaws.com\n" +
		"x-amz-content-sha256:" + goldenPayloadHash + "\n" +
		"x-amz-date:20250102T030405Z\n" +
		"x-amz-security-token:SESSIONEXAMPLE\n" +
		"\n" +
		"content-type;host;x-amz-content-sha256;x-amz-date;x-amz-security-token\n" +
		goldenPayloadHash
	if canonical != want {
		t.Errorf("canonical request\n%s\nwant\n%s", canonical, want)
	}
	if signed != "content-type;host;x-amz-content-sha256;x-amz-date;x-amz-security-token" {
		t.Errorf("signed headers %q", signed)
	}

	// The payload hash is the SHA-256 of the body as sent.
	sum := sha256.Sum256(goldenBody)
	if hex.EncodeToString(sum[:]) != res.ContentSHA256 {
		t.Error("payload hash is not the SHA-256 of the body")
	}
}

// hmacSHA256 is checked against the RFC 4231 test vectors, so the signature
// chain rests on a primitive that is known correct, not on itself.
func TestHMACSHA256RFC4231Vectors(t *testing.T) {
	for _, tc := range []struct {
		name, key, data, want string
	}{
		{"case 1", strings.Repeat("\x0b", 20), "Hi There", "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7"},
		{"case 2", "Jefe", "what do ya want for nothing?", "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"},
		{"case 6", strings.Repeat("\xaa", 131), "Test Using Larger Than Block-Size Key - Hash Key First", "60e431591ee0b67f0d8a26aacbf5b77f8e0bc6213728c5140546040f0ee37f54"},
		{"case 7", strings.Repeat("\xaa", 131), "This is a test using a larger than block-size key and a larger than block-size data. The key needs to be hashed before being used by the HMAC algorithm.", "9b09ffa71b942fcb27635fbcd5b0e944bfdc63644f0713938a7f51535c3a35e2"},
	} {
		if got := hex.EncodeToString(hmacSHA256([]byte(tc.key), []byte(tc.data))); got != tc.want {
			t.Errorf("%s: %s", tc.name, got)
		}
	}
}

func TestSigV4CanonicalURI(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/model/vendor.test-v1%3A0/converse-stream", "/model/vendor.test-v1%253A0/converse-stream"},
		{"/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A1%3Ainference-profile%2Fus.anthropic.claude-3-5-sonnet/converse-stream",
			"/model/arn%253Aaws%253Abedrock%253Aus-east-1%253A1%253Ainference-profile%252Fus.anthropic.claude-3-5-sonnet/converse-stream"},
		{"/foundation-models", "/foundation-models"},
		{"/model/us.anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse-stream", "/model/us.anthropic.claude-3-5-sonnet-20241022-v2%253A0/converse-stream"},
		{"/", "/"},
	} {
		if got := sigv4CanonicalURI(tc.in); got != tc.want {
			t.Errorf("canonical uri %q = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSigV4CanonicalQuery(t *testing.T) {
	got, err := sigv4CanonicalQuery("b=2&a=1&a=0")
	if err != nil || got != "a=0&a=1&b=2" {
		t.Errorf("query %q %v", got, err)
	}
	if got, err := sigv4CanonicalQuery(""); err != nil || got != "" {
		t.Errorf("empty query %q %v", got, err)
	}
	// Query values are strictly encoded once from their decoded form: a
	// form-encoded "+" becomes %20, while a value already carried as %3A
	// stays %3A. Only the path is encoded a second time.
	if got, _ := sigv4CanonicalQuery("marker=a+b&x=a%3Ab"); got != "marker=a%20b&x=a%3Ab" {
		t.Errorf("encoded values %q", got)
	}
	if _, err := sigv4CanonicalQuery("a=%zz"); !errors.Is(err, errInvalidEndpoint) {
		t.Errorf("bad query %v", err)
	}
}

func TestSigV4NoSessionOmitsTokenHeader(t *testing.T) {
	r := goldenReq
	r.Creds = awsCredentials{AccessKey: "AKIDEXAMPLE", SecretKey: "exampleSecret"}
	res, err := sigv4Sign(r)
	if err != nil {
		t.Fatal(err)
	}
	if res.SecurityToken != "" {
		t.Errorf("security token %q", res.SecurityToken)
	}
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20250102/us-east-1/bedrock/aws4_request, " +
		"SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date, Signature=" + res.Signature
	if res.Authorization != want {
		t.Errorf("authorization %q", res.Authorization)
	}
	if res.Signature == goldenSignature {
		t.Error("the session token must change the signature")
	}
	// Same inputs, same signature: the signer is deterministic.
	again, _ := sigv4Sign(r)
	if again.Signature != res.Signature || again.Authorization != res.Authorization {
		t.Error("signing the same request twice produced different headers")
	}
}

func TestSigV4HostKeepsPortAndOmitsAbsentContentType(t *testing.T) {
	r := sigv4Request{
		Method: "GET",
		Host:   "127.0.0.1:8080",
		Path:   "/foundation-models",
		Body:   nil,
		Region: "us-west-2",
		Creds:  awsCredentials{AccessKey: "AKID", SecretKey: "secret"},
		Now:    goldenNow,
	}
	res, err := sigv4Sign(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Authorization, "Credential=AKID/20250102/us-west-2/bedrock/aws4_request") {
		t.Errorf("scope in %q", res.Authorization)
	}
	if !strings.HasSuffix(res.Authorization, "SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature="+res.Signature) {
		t.Errorf("signed headers in %q", res.Authorization)
	}
	// An empty body hashes to the SHA-256 of nothing.
	if res.ContentSHA256 != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Errorf("empty payload hash %s", res.ContentSHA256)
	}
	canonical, _, _ := sigv4Canonical(r, res.AmzDate, res.ContentSHA256)
	if !strings.Contains(canonical, "host:127.0.0.1:8080\n") || strings.Contains(canonical, "content-type") {
		t.Errorf("canonical request\n%s", canonical)
	}
}

func TestSigV4RefreshesDateOnEverySign(t *testing.T) {
	first, err := sigv4Sign(goldenReq)
	if err != nil {
		t.Fatal(err)
	}
	later := goldenReq
	later.Now = goldenNow.Add(7 * time.Second)
	second, err := sigv4Sign(later)
	if err != nil {
		t.Fatal(err)
	}
	if second.AmzDate != "20250102T030412Z" {
		t.Errorf("amz date %q", second.AmzDate)
	}
	if second.Signature == first.Signature || second.Authorization == first.Authorization {
		t.Error("a later clock must produce a fresh signature")
	}
	// A local clock is normalized to UTC.
	local := goldenReq
	local.Now = goldenNow.In(time.FixedZone("offset", 3600))
	if third, _ := sigv4Sign(local); third.AmzDate != first.AmzDate || third.Signature != first.Signature {
		t.Error("the zone of the clock must not leak into the signature")
	}
}

func TestSigV4RefusesIncompleteCredentialsAndBadInputs(t *testing.T) {
	for _, creds := range []awsCredentials{
		{},
		{AccessKey: "AKIDEXAMPLE"},
		{SecretKey: "exampleSecret"},
		{AccessKey: " ", SecretKey: "exampleSecret"},
		{AccessKey: "AKIDEXAMPLE", SecretKey: "exampleSecret", Session: "bad\ntoken"},
		{AccessKey: "AKID\rEXAMPLE", SecretKey: "exampleSecret"},
	} {
		r := goldenReq
		r.Creds = creds
		if _, err := sigv4Sign(r); !errors.Is(err, errAWSCredentials) {
			t.Errorf("%+v: %v", creds, err)
		}
	}
	for _, region := range []string{"", "us-east-1 ", "US_EAST_1", "us-east-1.amazonaws.com", "bedrock"} {
		r := goldenReq
		r.Region = region
		// ValidAWSRegion trims, so only the malformed shapes fail here.
		if ValidAWSRegion(region) {
			continue
		}
		if _, err := sigv4Sign(r); !errors.Is(err, ErrInvalidOptions) || !strings.Contains(err.Error(), "region") {
			t.Errorf("region %q: %v", region, err)
		}
	}
	r := goldenReq
	r.Region = "US-EAST-1"
	if res, err := sigv4Sign(r); err != nil || !strings.Contains(res.Authorization, "/us-east-1/bedrock/aws4_request") {
		t.Errorf("region is lowercased for the scope: %v %q", err, res.Authorization)
	}
	r = goldenReq
	r.Now = time.Unix(-1, 0)
	if _, err := sigv4Sign(r); err == nil || !strings.Contains(err.Error(), "clock") {
		t.Errorf("pre-epoch clock: %v", err)
	}
	r = goldenReq
	r.RawQuery = "a=%zz"
	if _, err := sigv4Sign(r); !errors.Is(err, errInvalidEndpoint) {
		t.Errorf("bad query: %v", err)
	}

	// secrets lists every nonempty part, so a transcript can be scrubbed
	// of the access ID as well as the secret.
	got := goldenCreds.secrets()
	if strings.Join(got, ",") != "AKIDEXAMPLE,exampleSecret,SESSIONEXAMPLE" {
		t.Errorf("secrets %v", got)
	}
	if n := len(awsCredentials{AccessKey: " "}.secrets()); n != 0 {
		t.Errorf("blank secrets %d", n)
	}
}

// signSigV4 stamps a prepared request. The path is signed as it goes on the
// wire (RawPath), the hash matches the bytes the server receives, and the
// host header names the authority including a non-default port.
func TestSignSigV4StampsRequestMatchingWire(t *testing.T) {
	var (
		received    []byte
		auth, date  string
		token, hash string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, _ = io.ReadAll(r.Body)
		auth, date = r.Header.Get("Authorization"), r.Header.Get("X-Amz-Date")
		token, hash = r.Header.Get("X-Amz-Security-Token"), r.Header.Get("X-Amz-Content-Sha256")
		if r.Header.Get("Accept") != "application/vnd.amazon.eventstream" {
			t.Errorf("accept %q", r.Header.Get("Accept"))
		}
		if r.URL.EscapedPath() != "/model/vendor.test-v1%3A0/converse-stream" {
			t.Errorf("escaped path %q", r.URL.EscapedPath())
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/model/vendor.test-v1%3A0/converse-stream", bytes.NewReader(goldenBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.amazon.eventstream")
	sig, err := signSigV4(req, goldenBody, "us-east-1", goldenCreds, goldenNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Client().Do(req); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(received)
	if hex.EncodeToString(sum[:]) != hash || hash != goldenPayloadHash {
		t.Errorf("wire hash %s header %s", hex.EncodeToString(sum[:]), hash)
	}
	if date != "20250102T030405Z" || token != "SESSIONEXAMPLE" {
		t.Errorf("date %q token %q", date, token)
	}
	u, _ := url.Parse(srv.URL)
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20250102/us-east-1/bedrock/aws4_request, " +
		"SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date;x-amz-security-token, Signature=" + sig
	if auth != want {
		t.Errorf("authorization %q\nwant %q", auth, want)
	}
	if !strings.HasSuffix(sig, "") || len(sig) != 64 {
		t.Errorf("signature %q", sig)
	}
	// The signature is over the test server's authority, so it differs
	// from the golden one computed over the AWS host.
	if sig == goldenSignature || u.Host == "" {
		t.Error("a different host must produce a different signature")
	}
	// Preexisting auth headers are replaced, never appended to.
	req2, _ := http.NewRequest(http.MethodPost, srv.URL+"/model/x/converse-stream", bytes.NewReader(goldenBody))
	req2.Header.Set("Authorization", "Bearer stale")
	if _, err := signSigV4(req2, goldenBody, "us-east-1", goldenCreds, goldenNow); err != nil {
		t.Fatal(err)
	}
	if len(req2.Header.Values("Authorization")) != 1 || strings.HasPrefix(req2.Header.Get("Authorization"), "Bearer") {
		t.Errorf("stale authorization kept: %v", req2.Header.Values("Authorization"))
	}
	if len(req2.Header.Values("X-Amz-Security-Token")) != 1 {
		t.Errorf("security token %v", req2.Header.Values("X-Amz-Security-Token"))
	}
	// Incomplete credentials leave the request untouched.
	req3, _ := http.NewRequest(http.MethodPost, srv.URL+"/model/x/converse-stream", bytes.NewReader(goldenBody))
	if _, err := signSigV4(req3, goldenBody, "us-east-1", awsCredentials{}, goldenNow); !errors.Is(err, errAWSCredentials) {
		t.Errorf("incomplete: %v", err)
	}
	if req3.Header.Get("Authorization") != "" || req3.Header.Get("X-Amz-Date") != "" {
		t.Error("a refused signature stamped the request")
	}
}

// awsCredentials reads the pair at the moment of the call: the standard
// names unless the profile bound others, and the access ID always from
// AWS_ACCESS_KEY_ID.
func TestAWSCredentialsResolveAtSendTime(t *testing.T) {
	for _, n := range []string{awsAccessKeyEnv, awsSecretKeyEnv, awsSessionTokenEnv, awsBearerTokenEnv, "MY_SECRET", "MY_SESSION", "OTHER_SECRET"} {
		t.Setenv(n, "")
	}
	c := NewClient("https://bedrock-runtime.us-east-1.amazonaws.com", "", "bedrock", "en")
	t.Setenv(awsAccessKeyEnv, " AKIDEXAMPLE ")
	t.Setenv(awsSecretKeyEnv, "ambient-secret")
	t.Setenv(awsSessionTokenEnv, "ambient-session")
	got := c.awsCredentials()
	if got != (awsCredentials{AccessKey: "AKIDEXAMPLE", SecretKey: "ambient-secret", Session: "ambient-session"}) {
		t.Errorf("ambient %+v", got)
	}
	// A bound pair wins over the ambient secret and session.
	c.opts = Options{AWSSecretKeyEnv: "MY_SECRET", AWSSessionTokenEnv: "MY_SESSION"}
	t.Setenv("MY_SECRET", "bound-secret")
	if got = c.awsCredentials(); got != (awsCredentials{AccessKey: "AKIDEXAMPLE", SecretKey: "bound-secret", Session: ""}) {
		t.Errorf("bound %+v", got)
	}
	t.Setenv("MY_SESSION", "bound-session")
	if got = c.awsCredentials(); got.Session != "bound-session" || got.AccessKey != "AKIDEXAMPLE" {
		t.Errorf("bound session %+v", got)
	}
	// A cleared environment is seen at the next call: nothing is cached.
	t.Setenv(awsAccessKeyEnv, "")
	if got = c.awsCredentials(); got.AccessKey != "" {
		t.Errorf("cached access ID %+v", got)
	}

	// The bearer token: the profile key first, then the dedicated variable.
	t.Setenv(awsBearerTokenEnv, "env-bearer")
	if got := c.awsBearerToken(); got != "env-bearer" {
		t.Errorf("bearer %q", got)
	}
	c.APIKey = " profile-bearer "
	if got := c.awsBearerToken(); got != "profile-bearer" {
		t.Errorf("bearer %q", got)
	}
}
