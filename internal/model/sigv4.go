package model

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"
)

// awsService is the SigV4 service name of the Bedrock runtime. The host
// says bedrock-runtime; the signing scope and the derived key say bedrock.
const awsService = "bedrock"

// awsAlgorithm is the only signature version and hash this signer speaks.
const awsAlgorithm = "AWS4-HMAC-SHA256"

// The standard variable names the SigV4 key pair and the Bedrock bearer
// token are read from at the moment of a send, unless a profile bound
// others. Nothing here is ever cached past the request it signed.
const (
	awsAccessKeyEnv    = "AWS_ACCESS_KEY_ID"
	awsSecretKeyEnv    = "AWS_SECRET_ACCESS_KEY"
	awsSessionTokenEnv = "AWS_SESSION_TOKEN"
	awsBearerTokenEnv  = "AWS_BEARER_TOKEN_BEDROCK"
)

// awsCredentials is one attempt's SigV4 key pair.
type awsCredentials struct {
	AccessKey string
	SecretKey string
	Session   string // optional temporary-credential token
}

// errAWSCredentials is the fixed text for a SigV4 route without a usable key
// pair. It names the variables, never a value.
var errAWSCredentials = errors.New("AWS SigV4 credentials are unavailable: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or configure a Bedrock bearer API key")

// complete reports whether the pair can sign: both halves are present and no
// field carries a control byte, which never belongs in a header value.
func (c awsCredentials) complete() error {
	if strings.TrimSpace(c.AccessKey) == "" || strings.TrimSpace(c.SecretKey) == "" {
		return errAWSCredentials
	}
	for _, v := range []string{c.AccessKey, c.SecretKey, c.Session} {
		if strings.ContainsFunc(v, unicode.IsControl) {
			return errAWSCredentials
		}
	}
	return nil
}

// secrets lists the parts of the pair that must never reach a transcript.
func (c awsCredentials) secrets() []string {
	var out []string
	for _, v := range []string{c.AccessKey, c.SecretKey, c.Session} {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// awsCredentials resolves the SigV4 key pair from the environment at the
// moment of signing: under the standard names, or the ones the profile bound.
func (c *Client) awsCredentials() awsCredentials {
	secretEnv, sessionEnv := awsSecretKeyEnv, awsSessionTokenEnv
	if c != nil {
		if n := strings.TrimSpace(c.opts.AWSSecretKeyEnv); n != "" {
			secretEnv = n
		}
		if n := strings.TrimSpace(c.opts.AWSSessionTokenEnv); n != "" {
			sessionEnv = n
		}
	}
	return awsCredentials{
		AccessKey: strings.TrimSpace(os.Getenv(awsAccessKeyEnv)),
		SecretKey: strings.TrimSpace(os.Getenv(secretEnv)),
		Session:   strings.TrimSpace(os.Getenv(sessionEnv)),
	}
}

// awsBearerToken is the Bedrock bearer API key: the profile's resolved key,
// else the dedicated AWS variable.
func (c *Client) awsBearerToken() string {
	if c != nil {
		if k := strings.TrimSpace(c.APIKey); k != "" {
			return k
		}
	}
	return strings.TrimSpace(os.Getenv(awsBearerTokenEnv))
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// sigv4CanonicalURI re-encodes an already escaped request path for the
// canonical request. The path is signed as the client sent it, encoded once
// more: the unreserved characters and the "/" separators stay, every other
// byte including the "%" of an escape is encoded, so a ":" the URL carries as
// %3A is signed as %253A and an ARN slash carried as %2F as %252F.
func sigv4CanonicalURI(escapedPath string) string {
	segs := strings.Split(escapedPath, "/")
	for i, s := range segs {
		segs[i] = escapeSegment(s)
	}
	return strings.Join(segs, "/")
}

// sigv4CanonicalQuery sorts the query by strictly encoded name then value
// and joins the pairs with &, as the canonical request carries them.
func sigv4CanonicalQuery(rawQuery string) (string, error) {
	if rawQuery == "" {
		return "", nil
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", errInvalidEndpoint
	}
	pairs := make([]string, 0, len(values))
	for name, vs := range values {
		for _, v := range vs {
			pairs = append(pairs, escapeSegment(name)+"="+escapeSegment(v))
		}
	}
	sort.Strings(pairs)
	return strings.Join(pairs, "&"), nil
}

// sigv4Request is everything one signature is computed over. Path is the
// escaped request path and RawQuery the encoded query, exactly as they go
// on the wire; Host is the authority including a non-default port.
type sigv4Request struct {
	Method      string
	Host        string
	Path        string
	RawQuery    string
	Body        []byte
	ContentType string // empty when the request carries none
	Region      string
	Creds       awsCredentials
	Now         time.Time
}

// sigv4Result is the header set one signature produces.
type sigv4Result struct {
	Authorization string
	AmzDate       string
	ContentSHA256 string
	SecurityToken string
	Signature     string
}

// sigv4Canonical is the canonical request and the signed header list one
// signature is computed over. The signed header set is fixed: content-type
// when present, host, x-amz-content-sha256 and x-amz-date, plus
// x-amz-security-token when the credentials carry a session. The URI is the
// escaped request path encoded once more; the query is sorted and encoded.
func sigv4Canonical(r sigv4Request, amzDate, payloadHash string) (canonical, signed string, err error) {
	query, err := sigv4CanonicalQuery(r.RawQuery)
	if err != nil {
		return "", "", err
	}
	headers := map[string]string{
		"host":                 r.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if ct := strings.TrimSpace(r.ContentType); ct != "" {
		headers["content-type"] = ct
	}
	if r.Creds.Session != "" {
		headers["x-amz-security-token"] = r.Creds.Session
	}
	names := make([]string, 0, len(headers))
	for n := range headers {
		names = append(names, n)
	}
	sort.Strings(names)
	var canonicalHeaders strings.Builder
	for _, n := range names {
		canonicalHeaders.WriteString(n)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(strings.Join(strings.Fields(headers[n]), " "))
		canonicalHeaders.WriteByte('\n')
	}
	signed = strings.Join(names, ";")
	canonical = strings.ToUpper(r.Method) + "\n" + sigv4CanonicalURI(r.Path) + "\n" + query + "\n" +
		canonicalHeaders.String() + "\n" + signed + "\n" + payloadHash
	return canonical, signed, nil
}

// sigv4Sign computes the SigV4 headers of one request. The scope names the
// bedrock service over the region of the request and the date of the clock.
func sigv4Sign(r sigv4Request) (sigv4Result, error) {
	if err := r.Creds.complete(); err != nil {
		return sigv4Result{}, err
	}
	if !ValidAWSRegion(r.Region) {
		return sigv4Result{}, optionError("region", "an AWS region such as us-east-1")
	}
	region := strings.ToLower(strings.TrimSpace(r.Region))
	now := r.Now.UTC()
	if now.Before(time.Unix(0, 0)) {
		return sigv4Result{}, errors.New("SigV4 requires a clock after the Unix epoch")
	}
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	payloadHash := sha256Hex(r.Body)
	canonical, signed, err := sigv4Canonical(r, amzDate, payloadHash)
	if err != nil {
		return sigv4Result{}, err
	}
	scope := date + "/" + region + "/" + awsService + "/aws4_request"
	stringToSign := awsAlgorithm + "\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonical))
	key := hmacSHA256([]byte("AWS4"+r.Creds.SecretKey), []byte(date))
	key = hmacSHA256(key, []byte(region))
	key = hmacSHA256(key, []byte(awsService))
	key = hmacSHA256(key, []byte("aws4_request"))
	signature := hex.EncodeToString(hmacSHA256(key, []byte(stringToSign)))
	return sigv4Result{
		Authorization: awsAlgorithm + " Credential=" + r.Creds.AccessKey + "/" + scope + ", SignedHeaders=" + signed + ", Signature=" + signature,
		AmzDate:       amzDate,
		ContentSHA256: payloadHash,
		SecurityToken: r.Creds.Session,
		Signature:     signature,
	}, nil
}

// signSigV4 stamps req with the SigV4 headers of body at now and returns the
// signature, which becomes a secret of the attempt. The request's URL must
// carry its path escaped (Path decoded, RawPath matching) and its query
// already encoded, exactly as they go on the wire; nothing is rewritten
// after this point.
func signSigV4(req *http.Request, body []byte, region string, creds awsCredentials, now time.Time) (string, error) {
	host := req.URL.Host
	if req.Host != "" {
		host = req.Host
	}
	res, err := sigv4Sign(sigv4Request{
		Method:      req.Method,
		Host:        host,
		Path:        req.URL.EscapedPath(),
		RawQuery:    req.URL.RawQuery,
		Body:        body,
		ContentType: req.Header.Get("Content-Type"),
		Region:      region,
		Creds:       creds,
		Now:         now,
	})
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", res.Authorization)
	req.Header.Set("X-Amz-Date", res.AmzDate)
	req.Header.Set("X-Amz-Content-Sha256", res.ContentSHA256)
	if res.SecurityToken != "" {
		req.Header.Set("X-Amz-Security-Token", res.SecurityToken)
	}
	return res.Signature, nil
}
