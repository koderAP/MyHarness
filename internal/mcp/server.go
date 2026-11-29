package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/myharness/harness/internal/adapter"
	"github.com/myharness/harness/internal/adapter/native"
	"github.com/myharness/harness/internal/repomap"
	"github.com/myharness/harness/internal/store"
	"github.com/myharness/harness/internal/sys1"
)

const ProtocolVersion = "2025-11-25"

// Server exposes MyHarness's cost-saving capabilities (repo_map, search_code,
// cost_summary, compress_log) as an MCP JSON-RPC 2.0 server over stdio.
type Server struct {
	Workspace  string
	Store      *store.Store
	Sys1Client *sys1.Client
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id,omitempty"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ServeStdio reads newline-delimited JSON-RPC 2.0 requests from r and writes responses to w.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	enc := json.NewEncoder(w)

	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcReq
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(rpcResp{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		// Notifications have no ID and receive no response.
		if req.ID == nil && strings.HasPrefix(req.Method, "notifications/") {
			continue
		}
		resp := s.handle(ctx, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

func (s *Server) handle(ctx context.Context, req rpcReq) rpcResp {
	switch req.Method {
	case "initialize":
		return rpcResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": "myharness-mcp", "version": "0.1.0"},
			},
		}

	case "ping":
		return rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}

	case "tools/list":
		return rpcResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": []map[string]any{
					{
						"name":        "repo_map",
						"description": "Return a compact symbol map of the workspace within a character budget.",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"max_chars": map[string]any{"type": "integer", "description": "Max characters (default 3200)"},
							},
						},
					},
					{
						"name":        "search_code",
						"description": "Search workspace files by regex or literal code snippet with path/basename glob filtering.",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"pattern": map[string]any{"type": "string"},
								"glob":    map[string]any{"type": "string"},
							},
							"required": []string{"pattern"},
						},
					},
					{
						"name":        "cost_summary",
						"description": "Return per-model USD spend, token counts, and prompt-cache savings from MyHarness SQLite.",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"run_id": map[string]any{"type": "string", "description": "Optional single run_id filter"},
							},
						},
					},
					{
						"name":        "compress_log",
						"description": "Compress noisy build/test output locally ($0) via MyHarness-Sys1-1.7B-GRPO ACON compressor.",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"raw_output": map[string]any{"type": "string"},
							},
							"required": []string{"raw_output"},
						},
					},
				},
			},
		}

	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: err.Error()}}
		}
		text, isErr := s.callTool(ctx, p.Name, p.Arguments)
		return rpcResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]string{{"type": "text", "text": text}},
				"isError": isErr,
			},
		}

	default:
		return rpcResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (string, bool) {
	switch name {
	case "repo_map":
		var a struct {
			MaxChars int `json:"max_chars"`
		}
		_ = json.Unmarshal(rawArgs, &a)
		out, err := repomap.Generate(s.Workspace, a.MaxChars)
		if err != nil {
			return err.Error(), true
		}
		return out, false

	case "search_code":
		exec := &native.ToolExecutor{Workdir: s.Workspace, Permissions: adapter.PermReadOnly}
		res := exec.Execute(ctx, "search", string(rawArgs))
		return res.Output, res.Status == "failed"

	case "cost_summary":
		if s.Store == nil {
			return "event store not configured", true
		}
		var a struct {
			RunID string `json:"run_id"`
		}
		_ = json.Unmarshal(rawArgs, &a)
		rows, err := s.Store.UsageByModel(ctx, a.RunID)
		if err != nil {
			return err.Error(), true
		}
		b, _ := json.MarshalIndent(rows, "", "  ")
		return string(b), false

	case "compress_log":
		var a struct {
			RawOutput string `json:"raw_output"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return err.Error(), true
		}
		c := s.Sys1Client
		if c == nil {
			c = sys1.NewClient("")
		}
		out, err := c.CompressObservation(ctx, a.RawOutput)
		if err != nil {
			return err.Error(), true
		}
		return out, false

	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}
}
