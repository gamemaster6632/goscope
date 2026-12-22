package mcp_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/local/goscope/internal/mcp"
)

func TestMCPInitializeListAndCall(t *testing.T) {
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"goscope_api","arguments":{"patterns":["./internal/budget"],"max_bytes":1000}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"goscope_slice","arguments":{"target":"budget.New","max_bytes":1000}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := mcp.Serve(strings.NewReader(reqs), &out, "../.."); err != nil {
		t.Fatalf("Serve error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses (notification must not reply), got %d:\n%s", len(lines), out.String())
	}

	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 6 {
		t.Errorf("expected 6 MCP tools, got %d", len(listResp.Result.Tools))
	}

	var callResp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &callResp); err != nil {
		t.Fatalf("unmarshal tools/call: %v", err)
	}
	if callResp.Result.IsError {
		t.Fatalf("goscope_api returned error: %v", callResp.Result.Content)
	}
	if len(callResp.Result.Content) == 0 || !strings.Contains(callResp.Result.Content[0].Text, "DefaultMaxBytes") {
		t.Errorf("expected DefaultMaxBytes in compressed API outline, got: %v", callResp.Result.Content)
	}

	var sliceResp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &sliceResp); err != nil {
		t.Fatalf("unmarshal goscope_slice: %v", err)
	}
	if sliceResp.Result.IsError || len(sliceResp.Result.Content) == 0 || !strings.Contains(sliceResp.Result.Content[0].Text, "func New(maxBytes int)") {
		t.Errorf("unexpected goscope_slice response: %+v", sliceResp.Result)
	}
}

func TestMCPBudgetCapAndSafeRenameDefaults(t *testing.T) {
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"goscope_api","arguments":{"patterns":["./internal/budget"],"max_bytes":32}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"goscope_rename","arguments":{"target":"Load","new_name":"Load2"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"goscope_check","arguments":{"patterns":["./internal/budget"]}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := mcp.Serve(strings.NewReader(reqs), &out, "../.."); err != nil {
		t.Fatalf("Serve error: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses, got %d", len(lines))
	}

	var apiResp struct {
		Result struct {
			Content []struct{ Text string `json:"text"` } `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &apiResp); err != nil {
		t.Fatalf("unmarshal apiResp: %v", err)
	}
	if len(apiResp.Result.Content) == 0 || len(apiResp.Result.Content[0].Text) > 32 {
		t.Errorf("expected output strictly <= 32 bytes, got %d: %q", len(apiResp.Result.Content[0].Text), apiResp.Result.Content[0].Text)
	}

	var renameResp struct {
		Result struct {
			IsError bool                              `json:"isError"`
			Content []struct{ Text string `json:"text"` } `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &renameResp); err != nil {
		t.Fatalf("unmarshal renameResp: %v", err)
	}
	if !renameResp.Result.IsError || !strings.Contains(renameResp.Result.Content[0].Text, "ambiguous") {
		t.Errorf("expected ambiguous rename error for 'Load', got: %+v", renameResp.Result)
	}
}
