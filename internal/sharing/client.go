package sharing

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/king-ly01/lyon-business/internal/model"
	"github.com/king-ly01/lyon-business/internal/tools"
)

type AttachClient struct {
	ActorID     string
	desc        Descriptor
	mu          sync.Mutex
	totalUsage  model.Usage
	hostVersion string
	hostPID     int
}

func NewAttachClient(desc Descriptor) *AttachClient {
	return &AttachClient{
		ActorID:     rand.Text(),
		desc:        desc,
		hostVersion: strings.TrimSpace(desc.Version),
		hostPID:     desc.PID,
	}
}

func (c *AttachClient) Descriptor() Descriptor { return c.desc }

func (c *AttachClient) setHostInfo(version string, pid int) {
	c.mu.Lock()
	if v := strings.TrimSpace(version); v != "" {
		c.hostVersion = v
	}
	if pid > 0 {
		c.hostPID = pid
	}
	c.mu.Unlock()
}

// HostVersion returns the version reported by the live sharing host, or empty
// if the host predates version reporting.
func (c *AttachClient) HostVersion() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hostVersion
}

// HostPID returns the PID reported by the live sharing host.
func (c *AttachClient) HostPID() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hostPID
}

func (c *AttachClient) setTotalUsage(u model.Usage) {
	c.mu.Lock()
	c.totalUsage = u
	c.mu.Unlock()
}

// TotalUsage returns the latest cumulative session token usage observed from
// the host via state snapshots or terminal turn events.
func (c *AttachClient) TotalUsage() model.Usage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalUsage
}

var transportClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (c *AttachClient) do(ctx context.Context, path string, input any, status int) (io.ReadCloser, error) {
	method := http.MethodGet
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		method = http.MethodPost
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+c.desc.Addr+"/v1/"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.desc.Token)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := transportClient.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == status {
		return res.Body, nil
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 409:
		return nil, ErrConflict
	case 429:
		return nil, ErrQueueFull
	case 503:
		return nil, ErrHostClosed
	}
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	msg = bytes.TrimSpace(msg)
	if len(msg) == 0 {
		return nil, fmt.Errorf("%s: %s", path, res.Status)
	}
	return nil, fmt.Errorf("%s: %s: %s", path, res.Status, msg)
}

func (c *AttachClient) State(ctx context.Context) (*StateSnapshot, error) {
	body, err := c.do(ctx, "state", nil, 200)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var s StateSnapshot
	if err := json.NewDecoder(body).Decode(&s); err != nil {
		return nil, err
	}
	c.setHostInfo(s.HostVersion, s.HostPID)
	if s.TotalUsage != nil {
		c.setTotalUsage(*s.TotalUsage)
	}
	return &s, nil
}

func (c *AttachClient) Subscribe(ctx context.Context) (<-chan Event, <-chan error) {
	events := make(chan Event, 32)
	errs := make(chan error, 1)
	go func() {
		defer close(errs)
		defer close(events)
		if err := c.stream(ctx, events); err != nil && ctx.Err() == nil {
			errs <- err
		}
	}()
	return events, errs
}

func (c *AttachClient) stream(ctx context.Context, events chan<- Event) error {
	body, err := c.do(ctx, "events", nil, 200)
	if err != nil {
		return err
	}
	defer body.Close()
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, 16<<20)
	// A host may replay events this client already saw; snapshots carry state and always pass.
	var lastSeq uint64
	for scanner.Scan() {
		data, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		var ev Event
		if err := json.Unmarshal(data, &ev); err != nil {
			return err
		}
		if ev.Seq > 0 {
			if ev.Seq <= lastSeq && ev.Type != EventSnapshot {
				continue
			}
			lastSeq = max(lastSeq, ev.Seq)
		}
		if ev.TotalUsage != nil {
			c.setTotalUsage(*ev.TotalUsage)
		}
		select {
		case events <- ev:
		case <-ctx.Done():
			return ctx.Err()
		}
		if ev.Type == EventHostClosing {
			return ErrHostClosed
		}
	}
	if err := scanner.Err(); err != nil && err != io.ErrUnexpectedEOF {
		return err
	}
	return ErrHostClosed
}

func (c *AttachClient) SendPrompt(ctx context.Context, prompt string) (bool, error) {
	body, err := c.do(ctx, "messages", message{Actor: c.ActorID, Prompt: prompt}, 202)
	if err != nil {
		return false, err
	}
	defer body.Close()
	var r receipt
	err = json.NewDecoder(body).Decode(&r)
	return r.Queued, err
}

func (c *AttachClient) post(ctx context.Context, path string, v response) error {
	v.Actor = c.ActorID
	body, err := c.do(ctx, path, v, 200)
	if err != nil {
		return err
	}
	return body.Close()
}

func (c *AttachClient) SendApproval(ctx context.Context, reqID string, decision int) error {
	return c.post(ctx, "approvals", response{ID: reqID, Decision: &decision})
}

func (c *AttachClient) SendQuestion(ctx context.Context, reqID string, resp tools.QuestionResponse) error {
	return c.post(ctx, "questions", response{ID: reqID, Answer: &resp})
}

func (c *AttachClient) Cancel(ctx context.Context) error { return c.post(ctx, "cancel", response{}) }

// Compact asks the host to compact its history. The counts come back even when
// the host reports a failure in err.
func (c *AttachClient) Compact(ctx context.Context) (before, after int, err error) {
	body, err := c.do(ctx, "compact", actorRequest{Actor: c.ActorID}, 200)
	if err != nil {
		return 0, 0, err
	}
	defer body.Close()
	var r CompactResult
	if err := json.NewDecoder(body).Decode(&r); err != nil {
		return 0, 0, err
	}
	if r.Error != "" {
		return r.Before, r.After, errors.New(r.Error)
	}
	return r.Before, r.After, nil
}

func (c *AttachClient) SetEffort(ctx context.Context, effort string) error {
	body, err := c.do(ctx, "effort", effortRequest{Effort: effort}, 200)
	if err != nil {
		return err
	}
	return body.Close()
}
