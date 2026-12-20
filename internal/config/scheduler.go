package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

type AgentSchedule struct {
	Mode        string `json:"mode"`
	Concurrency int    `json:"concurrency"`
	Batch       int    `json:"batch"`
	Requests    int    `json:"requests"`
	Tokens      int    `json:"tokens"`
	Explore     string `json:"explore,omitempty"`
	Core        string `json:"core,omitempty"`
	Audit       string `json:"audit,omitempty"`
}

func DefaultSchedule() AgentSchedule {
	return AgentSchedule{Mode: "auto", Concurrency: 4, Batch: 64, Requests: 512}
}

var modelSecret = regexp.MustCompile(`(?i)(^|[^a-z0-9])(sk-[a-z0-9_-]{6,}|gh[pousr]_|github_pat_|akia[A-Z0-9]{12}|eyjhb|xox[baprs]-|AIza[0-9A-Za-z_-]{20}|bearer\s|authorization:|(?:api[-_ ]?key|token|secret|password)\s*[:=]|-----BEGIN .*PRIVATE KEY)`)

func (s *AgentSchedule) SetMode(mode string, n int) error {
	switch mode {
	case "auto", "balanced":
		n = 4
	case "eco":
		n = 2
	case "performance":
		n = 8
	case "turbo":
		n = 16
	case "manual":
		if n < 1 || n > 128 {
			return errors.New("manual concurrency must be 1..128")
		}
	default:
		return fmt.Errorf("unknown scheduler mode %q", mode)
	}
	s.Mode, s.Concurrency = mode, n
	return nil
}

func (s AgentSchedule) Ceiling() int {
	if s.Mode == "auto" {
		return 16
	}
	return s.Concurrency
}

func (s *AgentSchedule) Validate() error {
	if s.Requests < 1 || s.Tokens < 0 {
		return errors.New("requests must be positive; tokens must be nonnegative")
	}
	if s.Batch < 1 || s.Batch > 512 {
		return errors.New("batch must be 1..512")
	}
	for _, id := range []string{s.Explore, s.Core, s.Audit} {
		if len(id) > 256 || !utf8.ValidString(id) || strings.TrimSpace(id) != id || strings.IndexFunc(id, func(r rune) bool { return !unicode.IsPrint(r) || r == utf8.RuneError }) >= 0 || modelSecret.MatchString(id) {
			return errors.New("invalid model ID")
		}
	}
	if s.Concurrency < 1 || s.Concurrency > 128 {
		return errors.New("invalid concurrency")
	}
	return s.SetMode(s.Mode, s.Concurrency)
}

func LoadSchedule() (AgentSchedule, error) {
	s := DefaultSchedule()
	dir, err := ConfigDir()
	if err != nil {
		return s, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "agent-scheduler.json"))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(data, &fields); err != nil || fields == nil {
		return DefaultSchedule(), errors.New("invalid scheduler configuration")
	}
	for _, value := range fields {
		if string(value) == "null" {
			return DefaultSchedule(), errors.New("null scheduler setting")
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&s); err != nil || s.Validate() != nil {
		return DefaultSchedule(), errors.New("invalid scheduler configuration")
	}
	return s, nil
}

func SaveSchedule(s AgentSchedule) error {
	if err := s.Validate(); err != nil {
		return err
	}
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileSecure(filepath.Join(dir, "agent-scheduler.json"), data)
}
