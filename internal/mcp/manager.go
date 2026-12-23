package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/king-ly01/lyon-business/internal/config"
	"github.com/king-ly01/lyon-business/internal/permissions"
	"github.com/king-ly01/lyon-business/internal/tools"
)

type ServerStatus struct {
	Name      string
	Command   string
	URL       string
	Transport string
	Disabled  bool
	Connected bool
	ToolCount int
	Error     string
}

type lazyServerSpec struct {
	cfg  config.MCPServerConfig
	opts StartOptions
}

type Manager struct {
	mu       sync.Mutex
	clients  map[string]*Client
	toolsBy  map[string][]MCPToolInfo
	statuses map[string]ServerStatus
	lazy     map[string]lazyServerSpec
}

// NewLazyManager builds an MCP manager without spawning any subprocesses or opening
// network connections at startup. Configured servers are started on demand when
// load_mcp_tools is invoked, keeping cold-start RSS and initial prompt tokens minimal.
func NewLazyManager(globalServers, projectServers map[string]config.MCPServerConfig, projectTrusted bool) (*Manager, []error) {
	m := &Manager{
		clients:  make(map[string]*Client),
		toolsBy:  make(map[string][]MCPToolInfo),
		statuses: make(map[string]ServerStatus),
		lazy:     make(map[string]lazyServerSpec),
	}
	names := make([]string, 0, len(globalServers)+len(projectServers))
	for name := range globalServers {
		names = append(names, name)
	}
	for name := range projectServers {
		if _, exists := globalServers[name]; !exists {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	var errs []error
	for _, name := range names {
		cfg, global := globalServers[name]
		opts := StartOptions{Scope: "global"}
		project, exists := projectServers[name]
		if exists && !projectTrusted && global && !project.Disabled {
			errs = append(errs, fmt.Errorf("%w: blocked override of %s", ErrUntrustedProjectMCP, name))
		}
		if exists && (projectTrusted || !global) {
			cfg = project
			opts = StartOptions{Scope: "project", ProjectTrusted: projectTrusted}
		}
		status := ServerStatus{
			Name:      name,
			Command:   cfg.Command,
			URL:       cfg.URL,
			Transport: transportKind(cfg),
			Disabled:  cfg.Disabled,
		}
		if cfg.Disabled {
			m.statuses[name] = status
			continue
		}
		if err := opts.checkTrust(); err != nil {
			status.Disabled = true
			status.Error = err.Error()
			m.statuses[name] = status
			errs = append(errs, fmt.Errorf("%w: %s", err, name))
			continue
		}
		m.statuses[name] = status
		m.lazy[name] = lazyServerSpec{cfg: cfg, opts: opts}
	}
	return m, errs
}

func (m *Manager) EnabledServerNames() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[string]struct{})
	for name := range m.clients {
		seen[name] = struct{}{}
	}
	for name := range m.lazy {
		seen[name] = struct{}{}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (m *Manager) ensureServerStarted(ctx context.Context, name string, reg *tools.Registry) (int, error) {
	m.mu.Lock()
	if _, ok := m.clients[name]; ok {
		infos := m.toolsBy[name]
		m.registerServerToolsLocked(name, reg)
		m.mu.Unlock()
		return len(infos), nil
	}
	spec, ok := m.lazy[name]
	m.mu.Unlock()
	if !ok {
		return 0, fmt.Errorf("unknown or disabled MCP server %q", name)
	}

	client, err := StartClientWithOptions(ctx, name, spec.cfg, spec.opts)
	if err != nil {
		m.mu.Lock()
		st := m.statuses[name]
		st.Error = err.Error()
		m.statuses[name] = st
		m.mu.Unlock()
		return 0, err
	}
	toolList, err := client.ListTools(ctx)
	if err != nil {
		_ = client.Close()
		m.mu.Lock()
		st := m.statuses[name]
		st.Error = err.Error()
		m.statuses[name] = st
		m.mu.Unlock()
		return 0, fmt.Errorf("mcp server %q: list tools: %w", name, err)
	}

	m.mu.Lock()
	m.clients[name] = client
	m.toolsBy[name] = toolList
	st := m.statuses[name]
	st.Connected = true
	st.ToolCount = len(toolList)
	st.Error = ""
	m.statuses[name] = st
	m.mu.Unlock()

	if reg != nil {
		for _, info := range toolList {
			schema := info.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(defaultInputSchema)
			}
			reg.Register(&mcpTool{
				name:        sanitizeToolName("mcp__" + name + "__" + info.Name),
				origName:    info.Name,
				description: info.Description,
				schema:      schema,
				client:      client,
			})
		}
	}
	return len(toolList), nil
}

// RegisterLazyLoader registers a single lightweight load_mcp_tools tool when at least
// one MCP server is configured, avoiding upfront subprocess spawns and schema bloat.
func (m *Manager) RegisterLazyLoader(reg *tools.Registry) int {
	if m == nil || reg == nil {
		return 0
	}
	names := m.EnabledServerNames()
	if len(names) == 0 {
		return 0
	}
	reg.Register(&loadMCPToolsTool{
		mgr:     m,
		reg:     reg,
		servers: names,
	})
	return 1
}

type loadMCPToolsTool struct {
	mgr     *Manager
	reg     *tools.Registry
	servers []string
}

func (t *loadMCPToolsTool) Name() string                       { return "load_mcp_tools" }
func (t *loadMCPToolsTool) Capability() permissions.Capability { return permissions.CapMCP }
func (t *loadMCPToolsTool) Description() string {
	return "Lazily start and load tools from configured MCP servers (" + strings.Join(t.servers, ", ") + "). Call this only when you actually need an external MCP tool."
}
func (t *loadMCPToolsTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"server":{"type":"string","description":"Optional MCP server name to load (omit to load all configured servers)."}}}`)
}
func (t *loadMCPToolsTool) Execute(ctx context.Context, rawArgs json.RawMessage, env *tools.Env) (string, error) {
	var args struct {
		Server string `json:"server"`
	}
	if len(rawArgs) > 0 {
		_ = json.Unmarshal(rawArgs, &args)
	}
	targets := t.mgr.EnabledServerNames()
	if s := strings.TrimSpace(args.Server); s != "" {
		targets = []string{s}
	}
	var b strings.Builder
	total := 0
	var errs []string
	for _, name := range targets {
		n, err := t.mgr.ensureServerStarted(ctx, name, t.reg)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		total += n
		t.mgr.mu.Lock()
		infos := append([]MCPToolInfo(nil), t.mgr.toolsBy[name]...)
		t.mgr.mu.Unlock()
		for _, info := range infos {
			fmt.Fprintf(&b, "- %s: %s\n", sanitizeToolName("mcp__"+name+"__"+info.Name), info.Description)
		}
	}
	if total == 0 && len(errs) > 0 {
		return "", fmt.Errorf("failed to load MCP tools: %s", strings.Join(errs, "; "))
	}
	header := fmt.Sprintf("Loaded %d MCP tool(s):\n", total)
	if len(errs) > 0 {
		header += "Warnings: " + strings.Join(errs, "; ") + "\n"
	}
	return header + b.String(), nil
}

func StartAll(ctx context.Context, servers map[string]config.MCPServerConfig) (*Manager, []error) {
	return StartAllWithTrust(ctx, servers, nil, false)
}

// StartAllWithTrust starts global MCP servers and conditionally starts project MCP servers
// according to projectTrusted. Untrusted project entries never override global servers
// and never spawn subprocesses or connect over HTTP.
func StartAllWithTrust(ctx context.Context, globalServers, projectServers map[string]config.MCPServerConfig, projectTrusted bool) (*Manager, []error) {
	m := &Manager{
		clients:  make(map[string]*Client),
		toolsBy:  make(map[string][]MCPToolInfo),
		statuses: make(map[string]ServerStatus),
	}

	names := make([]string, 0, len(globalServers)+len(projectServers))
	for name := range globalServers {
		names = append(names, name)
	}
	for name := range projectServers {
		if _, exists := globalServers[name]; !exists {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	var errs []error
	for _, name := range names {
		cfg, global := globalServers[name]
		opts := StartOptions{Scope: "global"}
		project, exists := projectServers[name]
		if exists && !projectTrusted && global && !project.Disabled {
			errs = append(errs, fmt.Errorf("%w: blocked override of %s", ErrUntrustedProjectMCP, name))
		}
		if exists && (projectTrusted || !global) {
			cfg = project
			opts = StartOptions{Scope: "project", ProjectTrusted: projectTrusted}
		}
		status := ServerStatus{
			Name:      name,
			Command:   cfg.Command,
			URL:       cfg.URL,
			Transport: transportKind(cfg),
			Disabled:  cfg.Disabled,
		}
		if cfg.Disabled {
			m.statuses[name] = status
			continue
		}

		if err := opts.checkTrust(); err != nil {
			status.Disabled = true
			status.Error = err.Error()
			m.statuses[name] = status
			errs = append(errs, fmt.Errorf("%w: %s", err, name))
			continue
		}

		client, err := StartClientWithOptions(ctx, name, cfg, opts)
		if err != nil {
			status.Error = err.Error()
			m.statuses[name] = status
			errs = append(errs, err)
			continue
		}

		toolList, err := client.ListTools(ctx)
		if err != nil {
			_ = client.Close()
			status.Error = err.Error()
			m.statuses[name] = status
			errs = append(errs, fmt.Errorf("mcp server %q: list tools: %w", name, err))
			continue
		}

		m.clients[name] = client
		m.toolsBy[name] = toolList
		status.Connected = true
		status.ToolCount = len(toolList)
		m.statuses[name] = status
	}

	return m, errs
}

func sanitizeToolName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func (m *Manager) RegisterTools(reg *tools.Registry) int {
	if m == nil || reg == nil {
		return 0
	}
	names := make([]string, 0, len(m.clients))
	for name := range m.clients {
		names = append(names, name)
	}
	sort.Strings(names)

	count := 0
	for _, server := range names {
		client := m.clients[server]
		for _, info := range m.toolsBy[server] {
			schema := info.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(defaultInputSchema)
			}
			reg.Register(&mcpTool{
				name:        sanitizeToolName("mcp__" + server + "__" + info.Name),
				origName:    info.Name,
				description: info.Description,
				schema:      schema,
				client:      client,
			})
			count++
		}
	}
	return count
}

func (m *Manager) ServerStatuses() []ServerStatus {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ServerStatus, 0, len(m.statuses))
	names := make([]string, 0, len(m.statuses))
	for name := range m.statuses {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		out = append(out, m.statuses[name])
	}
	return out
}

func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.clients))
	for name := range m.clients {
		names = append(names, name)
	}
	sort.Strings(names)

	var errs []error
	for _, name := range names {
		if err := m.clients[name].Close(); err != nil {
			errs = append(errs, fmt.Errorf("mcp server %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

type mcpTool struct {
	name        string
	origName    string
	description string
	schema      json.RawMessage
	client      *Client
}

var (
	_ tools.Tool     = (*mcpTool)(nil)
	_ tools.RichTool = (*mcpTool)(nil)
)

func (t *mcpTool) Name() string                       { return t.name }
func (t *mcpTool) Description() string                { return t.description }
func (t *mcpTool) Capability() permissions.Capability { return permissions.CapMCP }
func sanitizeToolSchema(raw json.RawMessage) json.RawMessage {
	var obj map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &obj) != nil || obj == nil {
		obj = map[string]any{}
	}
	obj["type"] = "object"
	for _, forbidden := range []string{"oneOf", "anyOf", "allOf", "enum", "const", "not"} {
		delete(obj, forbidden)
	}
	props, ok := obj["properties"].(map[string]any)
	if !ok || props == nil {
		props = map[string]any{}
		obj["properties"] = props
	}
	if reqRaw, ok := obj["required"].([]any); ok {
		var filtered []string
		for _, item := range reqRaw {
			if k, ok := item.(string); ok {
				if _, exists := props[k]; exists {
					filtered = append(filtered, k)
				}
			}
		}
		if len(filtered) == 0 {
			delete(obj, "required")
		} else {
			obj["required"] = filtered
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return json.RawMessage(out)
}

func (t *mcpTool) Parameters() json.RawMessage { return sanitizeToolSchema(t.schema) }

func (t *mcpTool) ExecuteRich(ctx context.Context, args json.RawMessage, env *tools.Env) (tools.RichOutput, error) {
	out, isErr, err := t.client.CallTool(ctx, t.origName, args)
	if err != nil {
		return out, err
	}
	if isErr {
		msg := out.Text
		if strings.TrimSpace(msg) == "" {
			msg = "MCP tool returned an error"
		}
		return out, fmt.Errorf("%s", msg)
	}
	return out, nil
}

func (t *mcpTool) Execute(ctx context.Context, args json.RawMessage, env *tools.Env) (string, error) {
	out, err := t.ExecuteRich(ctx, args, env)
	return out.Text, err
}

// EnsureServerForTool lazily starts the MCP server owning an mcp__<server>__<tool> call
// if it has not been started yet, and returns the registered tool.
func (m *Manager) registerServerToolsLocked(server string, reg *tools.Registry) int {
	if reg == nil {
		return 0
	}
	client, ok := m.clients[server]
	if !ok {
		return 0
	}
	count := 0
	for _, info := range m.toolsBy[server] {
		schema := info.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(defaultInputSchema)
		}
		reg.Register(&mcpTool{
			name:        sanitizeToolName("mcp__" + server + "__" + info.Name),
			origName:    info.Name,
			description: info.Description,
			schema:      schema,
			client:      client,
		})
		count++
	}
	return count
}

func (m *Manager) EnsureServerForTool(ctx context.Context, toolName string, reg *tools.Registry) (tools.Tool, bool) {
	if m == nil || reg == nil || !strings.HasPrefix(toolName, "mcp__") {
		return nil, false
	}
	rest := strings.TrimPrefix(toolName, "mcp__")
	idx := strings.Index(rest, "__")
	if idx <= 0 {
		return nil, false
	}
	server := rest[:idx]
	if _, err := m.ensureServerStarted(ctx, server, reg); err != nil {
		return nil, false
	}
	m.mu.Lock()
	m.registerServerToolsLocked(server, reg)
	m.mu.Unlock()
	return reg.Get(toolName)
}

// ServerTools returns the discovered tools for a connected server.
func (m *Manager) ServerTools(server string) []MCPToolInfo {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]MCPToolInfo(nil), m.toolsBy[server]...)
}

// SanitizedToolName returns the full mcp__<server>__<tool> name.
func SanitizedToolName(server, tool string) string {
	return sanitizeToolName("mcp__" + server + "__" + tool)
}
