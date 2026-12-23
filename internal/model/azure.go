package model

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Azure OpenAI pins its wire by api-version query; these are the defaults
// for the two routes when neither the profile nor the environment names one.
const (
	azureDefaultVersion          = "2024-10-21"
	azureResponsesDefaultVersion = "2025-03-01-preview"
)

// azureRoute shapes a user copies from the portal or the docs, all without
// a query: the bare resource, /openai, /openai/v1, a full deployment route
// and the Responses routes.
var (
	azureDeploymentPath = regexp.MustCompile(`^(.*)/openai/deployments/([^/]+)(?:/(chat/completions|responses))?/?$`)
	azureV1Responses    = regexp.MustCompile(`^(.*)/openai/v1/responses/?$`)
	azureResponsesPath  = regexp.MustCompile(`^(.*)/openai/responses/?$`)
	azureOpenAIRoot     = regexp.MustCompile(`^(.*)/openai(?:/v1)?/?$`)
)

// errConflictingDeployment is the fixed text for an endpoint whose copied
// deployment differs from the selected model.
var errConflictingDeployment = errors.New("the endpoint path names a different deployment than the selected model")

// azurePrefix normalizes the root path to the prefix before /openai, and
// reports whether an explicit v1 Responses route was given and which
// deployment a copied dynamic route named.
func azurePrefix(path, deployment string) (prefix string, v1 bool, err error) {
	if m := azureDeploymentPath.FindStringSubmatch(path); m != nil {
		if m[2] != deployment {
			return "", false, errConflictingDeployment
		}
		return m[1], false, nil
	}
	if m := azureV1Responses.FindStringSubmatch(path); m != nil {
		return m[1], true, nil
	}
	if m := azureResponsesPath.FindStringSubmatch(path); m != nil {
		return m[1], false, nil
	}
	if m := azureOpenAIRoot.FindStringSubmatch(path); m != nil {
		return m[1], strings.HasSuffix(strings.TrimRight(path, "/"), "/v1"), nil
	}
	return strings.TrimRight(path, "/"), false, nil
}

// azureRoute builds the versioned endpoint. The deployment is the selected
// model itself, never a second property: the chat route puts it in the
// path, the Responses route in the body. Exactly one credential header is
// sent: api-key by default, a Bearer token when the profile says so.
func azureRoute(c *Client, req ChatRequest, api API) (Route, *identity, error) {
	u, err := parseEndpointURL(c.rawBase())
	if err != nil {
		return Route{}, nil, err
	}
	if err := requireSecureURL(u); err != nil {
		return Route{}, nil, err
	}
	key, err := c.requireKey()
	if err != nil {
		return Route{}, nil, err
	}
	deployment, err := validateModelID(req.Model, false)
	if err != nil {
		return Route{}, nil, err
	}
	auth := c.opts.AuthMode
	if auth == "" {
		auth = AuthAPIKey
	}
	prefix, v1, err := azurePrefix(splitRoot(u).path, deployment)
	if err != nil {
		return Route{}, nil, err
	}
	version := c.opts.APIVersion
	if version == "" {
		version = azureDefaultVersion
		if api == APIAzureResponses {
			version = azureResponsesDefaultVersion
		}
	}
	if !ValidAPIVersion(version) {
		return Route{}, nil, optionError("api_version", "a date YYYY-MM-DD with an optional -preview suffix")
	}
	id := &identity{api: api, root: endpointRoot{scheme: u.Scheme, host: strings.ToLower(u.Host), path: prefix}, model: deployment, version: version, auth: auth, key: key, profile: c.profile}
	endpoint := &url.URL{Scheme: u.Scheme, Host: id.root.host, RawQuery: url.Values{"api-version": {version}}.Encode()}
	if api == APIAzure {
		setSegmentPath(endpoint, prefix+"/openai/deployments/", deployment, "/chat/completions")
	} else if v1 {
		endpoint.Path = prefix + "/openai/v1/responses"
	} else {
		endpoint.Path = prefix + "/openai/responses"
	}
	headers := [][2]string{{"api-key", key}}
	if auth == AuthBearer {
		headers = [][2]string{{"Authorization", "Bearer " + key}}
	}
	route := Route{API: api, URL: endpoint.String(), Accept: "text/event-stream, application/json", Framing: framingSSE, AllowJSON: true, Headers: headers}
	return route, id, nil
}

// streamAzure sends one request on an Azure OpenAI route. Both routes reuse
// the OpenAI codecs and terminal checks; neither ever falls back to the
// other on a 404 or 405, which on Azure means a missing deployment.
func (c *Client) streamAzure(ctx context.Context, req ChatRequest, api API, onEvent func(StreamEvent), progress func(StreamProgress)) (*ChatResponse, error) {
	route, id, err := azureRoute(c, req, api)
	if err != nil {
		return nil, err
	}
	if err := c.rejectReflected(id.model, route.URL); err != nil {
		return nil, err
	}
	source := c.ReasoningSource(req.Model)
	var payload []byte
	if api == APIAzure {
		body, err := chatBodyMap(req, source)
		if err != nil {
			return nil, err
		}
		// The deployment is in the path; a model in the body would be a
		// second, possibly conflicting, name for it.
		delete(body, "model")
		payload, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	} else {
		body, err := responsesBodyMap(req)
		if err != nil {
			return nil, err
		}
		payload, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	prepared := Prepared{Route: route, Body: payload}
	return c.doStreamWithRetry(ctx, func() (*http.Request, error) {
		return prepared.newAttempt(ctx)
	}, func(resp *http.Response, emit func(StreamEvent)) (*ChatResponse, error) {
		if err := framingOK(resp, framingSSE, true); err != nil {
			return nil, err
		}
		if api == APIAzure {
			return c.parseChatAnswer(resp, emit, progress)
		}
		return parseResponsesStream(resp.Body, emit, c.errStyle(), &streamProgress{notify: progress})
	}, onEvent, source)
}
