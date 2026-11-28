package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// TestMCPContract spawns the built binary over stdio and validates every
// response the way the official MCP client SDK does: JSON-RPC 2.0 requires
// the "jsonrpc" field, and initialize/tools results must match the spec.
// A missing "jsonrpc" field makes the host reject the reply and time out —
// that exact bug shipped once, so it is checked explicitly.
func TestMCPContract(t *testing.T) {
	cmd := exec.Command("./inkling_mcp.exe")
	cmd.Stdin = strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"does/not/exist"}`,
		``,
	}, "\n"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("server run: %v (stderr: %s)", err, stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses (notification must produce none), got %d:\n%s", len(lines), stdout.String())
	}

	type msg struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *rpcError       `json:"error"`
	}
	var got []msg
	for i, line := range lines {
		var m msg
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("line %d is not JSON: %v\n%s", i+1, err, line)
		}
		if m.JSONRPC != "2.0" {
			t.Errorf("line %d missing/incorrect jsonrpc field: %q", i+1, m.JSONRPC)
		}
		if len(m.ID) == 0 {
			t.Errorf("line %d missing id", i+1)
		}
		got = append(got, m)
	}

	// id=1: initialize result schema
	var init struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Capabilities    json.RawMessage `json:"capabilities"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(got[0].Result, &init); err != nil {
		t.Fatalf("initialize result invalid: %v", err)
	}
	if init.ProtocolVersion == "" || len(init.Capabilities) == 0 || init.ServerInfo.Name == "" || init.ServerInfo.Version == "" {
		t.Errorf("initialize result incomplete: %s", got[0].Result)
	}

	// id=2: tools/list schema
	var tl struct {
		Tools []toolDef `json:"tools"`
	}
	if err := json.Unmarshal(got[1].Result, &tl); err != nil {
		t.Fatalf("tools/list result invalid: %v", err)
	}
	if len(tl.Tools) != 6 {
		t.Fatalf("expected 6 tools, got %d", len(tl.Tools))
	}
	want := map[string]bool{"search_bing_news": false, "feed_trends": false, "latest_news": false, "search_google_news": false, "list_site_news": false, "read_page": false}
	for _, tool := range tl.Tools {
		if _, ok := want[tool.Name]; ok {
			want[tool.Name] = true
		}
		if tool.Name == "" || tool.Description == "" {
			t.Errorf("tool missing name/description: %+v", tool)
		}
		var schema struct {
			Type       string `json:"type"`
			Properties any    `json:"properties"`
			Required   any    `json:"required"`
		}
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil || schema.Type != "object" || schema.Properties == nil {
			t.Errorf("tool %s has invalid inputSchema: %s", tool.Name, tool.InputSchema)
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("tool %s missing from tools/list", name)
		}
	}

	// id=3: JSON-RPC method-not-found error
	if got[2].Error == nil || got[2].Error.Code != -32601 {
		t.Errorf("expected -32601 error, got %+v", got[2].Error)
	}
}
