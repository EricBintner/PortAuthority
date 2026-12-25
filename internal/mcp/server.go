package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/client"
	"github.com/EricBintner/PortAuthority/internal/model"
)

const ProtocolVersion = "2024-11-05"

const ServerInstructions = "Before starting a dev server, call claim_ports(project_path, services?). If a port is already running, reuse it rather than starting another. Never kill processes by port or PID; call stop_ports(project_path, slot?) instead. If you hit EADDRINUSE, run 'port-authority inspect <port>'."

type Server struct {
	client    *client.Client
	agentName string
}

func NewServer(c *client.Client) *Server {
	return &Server{client: c}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type initializeParams struct {
	ClientInfo struct {
		Name string `json:"name"`
	} `json:"clientInfo"`
}

type callToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	// Allow large JSON-RPC payloads.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(out)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			continue
		}

		// Notifications have no ID and receive no response.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}

		resp := s.handle(ctx, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (s *Server) handle(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		if len(req.Params) > 0 {
			var p initializeParams
			if json.Unmarshal(req.Params, &p) == nil && p.ClientInfo.Name != "" {
				s.agentName = p.ClientInfo.Name
			}
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "port-authority",
					"version": broker.Version,
				},
				"instructions": ServerInstructions,
			},
		}
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": toolDefinitions()}}
	case "tools/call":
		var params callToolParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid params: " + err.Error()},
			}
		}
		result := s.callTool(ctx, params)
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result}
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func (s *Server) callTool(ctx context.Context, params callToolParams) toolResult {
	if err := s.client.EnsureDaemon(ctx); err != nil {
		return errToolResult("Port Authority daemon unavailable: " + err.Error())
	}

	switch params.Name {
	case "claim_ports":
		var req model.ClaimRequest
		if err := json.Unmarshal(params.Arguments, &req); err != nil {
			return errToolResult("invalid arguments: " + err.Error())
		}
		req.Actor = "agent"
		req.AgentName = s.agentName
		res, err := s.client.ClaimV2(ctx, req)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	case "stop_ports":
		var req model.StopRequest
		if err := json.Unmarshal(params.Arguments, &req); err != nil {
			return errToolResult("invalid arguments: " + err.Error())
		}
		req.Actor = "agent"
		req.AgentName = s.agentName
		res, err := s.client.Stop(ctx, req.LeaseID, req)
		if err != nil {
			return errToolResult(err.Error())
		}
		stopped := res.Stopped
		if stopped == nil {
			stopped = []model.StoppedTarget{}
		}
		skipped := res.SkippedForeign
		if skipped == nil {
			skipped = []model.SkippedForeign{}
		}
		return jsonToolResult(model.StopV2Response{
			Project:        res.ProjectName,
			Stopped:        stopped,
			SkippedForeign: skipped,
			Note:           res.Summary,
		})

	default:
		return errToolResult(fmt.Sprintf("unknown tool: %s", params.Name))
	}
}

func jsonToolResult(v any) toolResult {
	b, _ := json.Marshal(v)
	return toolResult{
		Content: []toolContent{{Type: "text", Text: string(b)}},
	}
}

func errToolResult(msg string) toolResult {
	return toolResult{
		Content: []toolContent{{Type: "text", Text: msg}},
		IsError: true,
	}
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "claim_ports",
			"description": "Get running or reserved ports for a project. Reuse running ports.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"project_path"},
				"properties": map[string]any{
					"project_path": map[string]any{
						"type":        "string",
						"description": "Absolute project or worktree path.",
					},
					"services": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Service slot names.",
					},
				},
			},
		},
		{
			"name":        "stop_ports",
			"description": "Stop live servers owned by a project (keeps reservations).",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"project_path"},
				"properties": map[string]any{
					"project_path": map[string]any{
						"type":        "string",
						"description": "Absolute project or worktree path.",
					},
					"slot": map[string]any{
						"type":        "string",
						"description": "Optional slot name.",
					},
				},
			},
		},
	}
}
