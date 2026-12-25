package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EricBintner/PortAuthority/internal/api"
	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/client"
	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/store"
)

type emptyScanner struct{}

func (emptyScanner) Scan(ctx context.Context) ([]model.LiveListener, error) {
	return []model.LiveListener{}, nil
}

func TestMCPHandshakeAndTwoTools(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "mcp-app")
	_ = os.MkdirAll(filepath.Join(repo, ".git"), 0o755)

	st, err := store.Open(filepath.Join(root, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	httpSrv := httptest.NewServer(api.NewServer(broker.New(st, emptyScanner{})).Handler())
	defer httpSrv.Close()

	mcpSrv := NewServer(client.New(httpSrv.URL))

	inputLines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"claude-code","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"claim_ports","arguments":{"project_path":"` + repo + `","services":["web","api"]}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"stop_ports","arguments":{"project_path":"` + repo + `"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"inspect_port","arguments":{"port":4100}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"release_project","arguments":{"project_path":"` + repo + `"}}}`,
	}

	var out bytes.Buffer
	if err := mcpSrv.Serve(context.Background(), strings.NewReader(strings.Join(inputLines, "\n")+"\n"), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 JSON-RPC responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}

	// 1. Verify initialize returns concise instructions (< 500 chars).
	var initResp struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	if initResp.Result.Instructions == "" || len(initResp.Result.Instructions) >= 500 {
		t.Fatalf("expected concise instructions (< 500 chars), got len=%d: %q", len(initResp.Result.Instructions), initResp.Result.Instructions)
	}

	// 2. Verify tools/list returns EXACTLY 2 tools and stays < 950 bytes.
	if len(lines[1]) >= 950 {
		t.Fatalf("expected tools/list response < 950 bytes, got %d bytes: %s", len(lines[1]), lines[1])
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 2 {
		t.Fatalf("expected exactly 2 MCP tools, got %d: %+v", len(listResp.Result.Tools), listResp.Result.Tools)
	}
	if listResp.Result.Tools[0].Name != "claim_ports" || listResp.Result.Tools[1].Name != "stop_ports" {
		t.Fatalf("unexpected tools: %+v", listResp.Result.Tools)
	}

	// 3. Verify claim_ports returns compact ClaimV2Response (ports + note).
	var claimRPC struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &claimRPC); err != nil {
		t.Fatalf("decode claim_ports RPC: %v", err)
	}
	if claimRPC.Result.IsError || len(claimRPC.Result.Content) != 1 {
		t.Fatalf("unexpected claim_ports result: %+v", claimRPC.Result)
	}
	if strings.Contains(claimRPC.Result.Content[0].Text, "\n") {
		t.Fatalf("expected compact single-line JSON for claim_ports, got: %s", claimRPC.Result.Content[0].Text)
	}
	var c2 model.ClaimV2Response
	if err := json.Unmarshal([]byte(claimRPC.Result.Content[0].Text), &c2); err != nil {
		t.Fatalf("decode ClaimV2Response: %v", err)
	}
	if c2.Project != "mcp-app" || c2.Ports["web"].Port != 4100 || c2.Note == "" {
		t.Fatalf("unexpected ClaimV2Response: %+v", c2)
	}

	// Verify clientInfo.name propagated as agentName into handshake event.
	events, err := st.ListEvents(10)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	foundAgent := false
	for _, ev := range events {
		if ev.Kind == model.EventLeaseGranted && ev.AgentName == "claude-code" {
			foundAgent = true
			break
		}
	}
	if !foundAgent {
		t.Fatalf("expected LEASE_GRANTED event with agentName=claude-code, got %+v", events)
	}

	// 4. Verify stop_ports returns compact StopV2Response.
	var stopRPC struct {
		Result toolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &stopRPC); err != nil {
		t.Fatalf("decode stop_ports RPC: %v", err)
	}
	if stopRPC.Result.IsError || len(stopRPC.Result.Content) != 1 {
		t.Fatalf("unexpected stop_ports result: %+v", stopRPC.Result)
	}
	var s2 model.StopV2Response
	if err := json.Unmarshal([]byte(stopRPC.Result.Content[0].Text), &s2); err != nil {
		t.Fatalf("decode StopV2Response: %v", err)
	}
	if s2.Project != "mcp-app" || s2.Note == "" {
		t.Fatalf("unexpected StopV2Response: %+v", s2)
	}

	// 5. Verify dropped legacy tools return errors.
	for idx, name := range []string{"inspect_port", "release_project"} {
		var errRPC struct {
			Result toolResult `json:"result"`
		}
		if err := json.Unmarshal([]byte(lines[4+idx]), &errRPC); err != nil {
			t.Fatalf("decode %s RPC: %v", name, err)
		}
		if !errRPC.Result.IsError {
			t.Fatalf("expected %s to be removed and return isError=true, got %+v", name, errRPC.Result)
		}
	}
}
