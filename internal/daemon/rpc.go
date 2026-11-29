package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// RPCRequest is a JSON-RPC 2.0 request envelope over the local Unix socket.
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCResponse is a JSON-RPC 2.0 response envelope.
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError carries a JSON-RPC error code and message.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Server exposes Engine over a local Unix domain socket.
type Server struct {
	Engine     *Engine
	SocketPath string
	ln         net.Listener
}

// NewServer creates a Unix-socket JSON-RPC server for Engine.
func NewServer(engine *Engine, socketPath string) *Server {
	return &Server{Engine: engine, SocketPath: socketPath}
}

// ListenAndServe starts accepting connections until ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(s.SocketPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(s.SocketPath)

	ln, err := net.Listen("unix", s.SocketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", s.SocketPath, err)
	}
	s.ln = ln
	defer func() {
		_ = ln.Close()
		_ = os.Remove(s.SocketPath)
	}()

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.handleConn(ctx, conn)
	}
}

// ServeConn serves JSON-RPC requests over an already-established net.Conn (e.g. net.Pipe in tests).
func (s *Server) ServeConn(ctx context.Context, conn net.Conn) {
	s.handleConn(ctx, conn)
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	enc := json.NewEncoder(conn)

	for sc.Scan() {
		var req RPCRequest
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			_ = enc.Encode(RPCResponse{
				JSONRPC: "2.0",
				Error:   &RPCError{Code: -32700, Message: "parse error"},
			})
			continue
		}
		resp := s.dispatch(ctx, req)
		_ = enc.Encode(resp)
	}
}

func (s *Server) dispatch(ctx context.Context, req RPCRequest) RPCResponse {
	okResp := func(v any) RPCResponse {
		b, _ := json.Marshal(v)
		return RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: b}
	}
	errResp := func(code int, err error) RPCResponse {
		return RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &RPCError{Code: code, Message: err.Error()}}
	}

	switch req.Method {
	case "health":
		return okResp(map[string]any{
			"status":    "ok",
			"workspace": s.Engine.Workspace,
			"adapters":  s.Engine.Adapters.List(),
		})

	case "run.start":
		var p struct {
			StartRunRequest
			Wait bool `json:"wait"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return errResp(-32602, err)
		}
		run, err := s.Engine.StartRun(ctx, p.StartRunRequest, p.Wait)
		if err != nil {
			return errResp(-32000, err)
		}
		return okResp(run)

	case "run.resume":
		var p struct {
			ResumeRunRequest
			Wait bool `json:"wait"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return errResp(-32602, err)
		}
		run, err := s.Engine.ResumeRun(ctx, p.ResumeRunRequest, p.Wait)
		if err != nil {
			return errResp(-32000, err)
		}
		return okResp(run)

	case "run.cancel":
		var p struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return errResp(-32602, err)
		}
		if err := s.Engine.CancelRun(p.RunID); err != nil {
			return errResp(-32000, err)
		}
		return okResp(map[string]string{"status": "cancelled"})

	case "run.get":
		var p struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return errResp(-32602, err)
		}
		run, err := s.Engine.Store.GetRun(ctx, p.RunID)
		if err != nil {
			return errResp(-32000, err)
		}
		return okResp(run)

	case "run.list":
		var p struct {
			Limit int `json:"limit"`
		}
		_ = json.Unmarshal(req.Params, &p)
		runs, err := s.Engine.Store.ListRuns(ctx, p.Limit)
		if err != nil {
			return errResp(-32000, err)
		}
		return okResp(runs)

	case "run.files":
		var p struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return errResp(-32602, err)
		}
		files, err := s.Engine.Store.ListFilesTouched(ctx, p.RunID)
		if err != nil {
			return errResp(-32000, err)
		}
		return okResp(files)

	case "run.events":
		var p struct {
			RunID    string `json:"run_id"`
			AfterSeq int64  `json:"after_seq"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return errResp(-32602, err)
		}
		evs, err := s.Engine.Store.ListEvents(ctx, p.RunID, p.AfterSeq)
		if err != nil {
			return errResp(-32000, err)
		}
		return okResp(evs)

	case "cost.summary":
		var p struct {
			RunID string `json:"run_id"`
		}
		_ = json.Unmarshal(req.Params, &p)
		summary, err := s.Engine.Store.UsageByModel(ctx, p.RunID)
		if err != nil {
			return errResp(-32000, err)
		}
		return okResp(summary)

	case "run.reproject":
		var p struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return errResp(-32602, err)
		}
		if err := s.Engine.Store.RebuildRunProjection(ctx, p.RunID); err != nil {
			return errResp(-32000, err)
		}
		run, err := s.Engine.Store.GetRun(ctx, p.RunID)
		if err != nil {
			return errResp(-32000, err)
		}
		return okResp(run)

	default:
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &RPCError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

// Call sends a single JSON-RPC request to a running harnessd Unix socket.
func Call(socketPath, method string, params any, out any) error {
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	return CallConn(conn, method, params, out)
}

// CallConn sends a single JSON-RPC request over an existing net.Conn.
func CallConn(conn net.Conn, method string, params any, out any) error {

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	req := RPCRequest{JSONRPC: "2.0", ID: 1, Method: method, Params: rawParams}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return err
	}

	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	if !sc.Scan() {
		return fmt.Errorf("empty response from harnessd")
	}
	var resp RPCResponse
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("harnessd error (%d): %s", resp.Error.Code, resp.Error.Message)
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}
