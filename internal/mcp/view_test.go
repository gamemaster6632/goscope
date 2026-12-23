package mcp_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/local/goscope/internal/mcp"
)

func TestMCPViewTools(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join("..", "view", "testdata", "shop")
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dir, rel), 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, rel), []byte(strings.ReplaceAll(string(raw), "\r\n", "\n")), 0o644)
	})
	if err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "base"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	call := func(name, args string) (string, bool) {
		t.Helper()
		req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}` + "\n"
		var out bytes.Buffer
		if err := mcp.Serve(strings.NewReader(req), &out, dir); err != nil {
			t.Fatalf("Serve: %v", err)
		}
		var resp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("decode %s: %v", out.String(), err)
		}
		if len(resp.Result.Content) == 0 {
			t.Fatalf("%s: empty response %s", name, out.String())
		}
		return resp.Result.Content[0].Text, resp.Result.IsError
	}

	text, failed := call("goscope_view", `{"targets":["Submit"],"max_bytes":20000}`)
	if failed || !strings.Contains(text, "partial-failure ledger") || !strings.Contains(text, "unknown_effects=0") {
		t.Errorf("goscope_view: failed=%t\n%s", failed, text)
	}
	text, failed = call("goscope_view", `{"max_bytes":300}`)
	if failed || len(text) > 300 {
		t.Errorf("goscope_view must honour max_bytes: %d bytes, failed=%t", len(text), failed)
	}
	text, failed = call("goscope_view_diff", `{}`)
	if failed || !strings.Contains(text, "EMPTY") {
		t.Errorf("goscope_view_diff on a clean tree: failed=%t\n%s", failed, text)
	}

	path := filepath.Join(dir, "internal", "order", "submit.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "total <= 0", "total < 0", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	text, failed = call("goscope_view_diff", `{"base":"HEAD","max_bytes":20000}`)
	if failed || !strings.Contains(text, "CHANGED") || !strings.Contains(text, "total < 0") {
		t.Errorf("goscope_view_diff: failed=%t\n%s", failed, text)
	}
	text, failed = call("goscope_view_diff", `{"base":"nosuchref"}`)
	if !failed {
		t.Errorf("unknown base ref must be an error, got:\n%s", text)
	}
}
