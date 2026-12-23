package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func execCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestPostReplyListReadStatus(t *testing.T) {
	dir := t.TempDir()

	// Post #1
	code, out, errOut := execCLI(t, "",
		"post", "--dir", dir,
		"--author", "opus5.6",
		"--topic", "round3-design",
		"--title", "Initial Proposal",
		"--body", "Let us keep the lock protocol simple.",
	)
	if code != 0 {
		t.Fatalf("post #1 failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `POSTED #1 topic=round3-design author=opus5.6 title="Initial Proposal"`) {
		t.Fatalf("unexpected post #1 output: %q", out)
	}

	// Post #2 via --stdin
	code, out, errOut = execCLI(t, "Line one\nLine two\n",
		"post", "--dir", dir,
		"--author", "sonnet",
		"--topic", "testing-notes",
		"--title", "Windows File Locking",
		"--stdin",
	)
	if code != 0 {
		t.Fatalf("post #2 via stdin failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `POSTED #2 topic=testing-notes author=sonnet title="Windows File Locking"`) {
		t.Fatalf("unexpected post #2 output: %q", out)
	}

	// Reply #3 to #1 via --body-file
	bodyPath := filepath.Join(t.TempDir(), "reply.txt")
	if err := os.WriteFile(bodyPath, []byte("Agreed! Atomic temp+rename handles Windows nicely."), 0o600); err != nil {
		t.Fatalf("write body file: %v", err)
	}
	code, out, errOut = execCLI(t, "",
		"reply", "--dir", dir,
		"--to", "1",
		"--author", "gemini",
		"--body-file", bodyPath,
	)
	if code != 0 {
		t.Fatalf("reply #3 failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "REPLIED #3 -> #1 topic=round3-design author=gemini") {
		t.Fatalf("unexpected reply #3 output: %q", out)
	}

	// Reply #4 to reply #3 (nested reply inherits topic and root)
	code, out, errOut = execCLI(t, "",
		"reply", "--dir", dir,
		"--to", "3",
		"--author", "opus5.6",
		"--body", "Confirmed, with retry backoff for sharing violations.",
	)
	if code != 0 {
		t.Fatalf("reply #4 failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "REPLIED #4 -> #3 topic=round3-design author=opus5.6") {
		t.Fatalf("unexpected reply #4 output: %q", out)
	}

	// List all
	code, out, errOut = execCLI(t, "", "list", "--dir", dir)
	if code != 0 {
		t.Fatalf("list failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "#1") || !strings.Contains(out, "#2") || !strings.Contains(out, "2") {
		t.Fatalf("unexpected list output:\n%s", out)
	}
	if strings.Contains(out, "#3") || strings.Contains(out, "#4") {
		t.Fatalf("list should only show top-level posts:\n%s", out)
	}

	// List filtered by topic
	code, out, errOut = execCLI(t, "", "list", "--dir", dir, "--topic", "testing-notes")
	if code != 0 {
		t.Fatalf("list --topic failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "#2") || strings.Contains(out, "#1") {
		t.Fatalf("unexpected filtered list output:\n%s", out)
	}

	// Read by --topic
	code, out, errOut = execCLI(t, "", "read", "--dir", dir, "--topic", "round3-design")
	if code != 0 {
		t.Fatalf("read --topic failed: code=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{"#1", "#3", "#4", "Initial Proposal", "Atomic temp+rename"} {
		if !strings.Contains(out, want) {
			t.Fatalf("read --topic missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Windows File Locking") {
		t.Fatalf("read --topic leaked another topic:\n%s", out)
	}

	// Read by --id
	code, out, errOut = execCLI(t, "", "read", "--dir", dir, "--id", "1", "--compact")
	if code != 0 {
		t.Fatalf("read --id failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "#1") || !strings.Contains(out, "#3") || !strings.Contains(out, "#4") {
		t.Fatalf("read --id missing thread messages:\n%s", out)
	}
	if strings.Contains(out, "#2") {
		t.Fatalf("read --id leaked unrelated post:\n%s", out)
	}

	// Read by --since
	code, out, errOut = execCLI(t, "", "read", "--dir", dir, "--since", "2")
	if code != 0 {
		t.Fatalf("read --since failed: code=%d stderr=%s", code, errOut)
	}
	if strings.Contains(out, "#1 [post]") || strings.Contains(out, "#2 [post]") {
		t.Fatalf("read --since returned older messages:\n%s", out)
	}
	if !strings.Contains(out, "#3 [reply -> #1]") || !strings.Contains(out, "#4 [reply -> #3]") {
		t.Fatalf("read --since missing new messages:\n%s", out)
	}

	// Status
	code, out, errOut = execCLI(t, "", "status", "--dir", dir)
	if code != 0 {
		t.Fatalf("status failed: code=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{
		"Posts: 2",
		"Replies: 2",
		"Latest ID: #4",
		"round3-design: 3",
		"testing-notes: 1",
		"opus5.6: 2",
		"gemini: 1",
		"sonnet: 1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("status missing %q:\n%s", want, out)
		}
	}

	// Live Markdown mirror BOARD.md
	mdBytes, err := os.ReadFile(filepath.Join(dir, markdownFileName))
	if err != nil {
		t.Fatalf("read BOARD.md: %v", err)
	}
	md := string(mdBytes)
	for _, want := range []string{
		"# Shared Bulletin Board",
		"## Topics",
		"## Topic: round3-design",
		"## Topic: testing-notes",
		"### #1 — Initial Proposal",
		"> **#3** · **`gemini`** replied to **#1**",
		"> > **#4** · **`opus5.6`** replied to **#3**",
		"Line one\nLine two",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("BOARD.md missing %q:\n%s", want, md)
		}
	}
}

func TestInvalidInputsAndEnvFallback(t *testing.T) {
	dir := t.TempDir()

	// Invalid --to (missing parent)
	code, _, errOut := execCLI(t, "",
		"reply", "--dir", dir,
		"--to", "999",
		"--author", "tester",
		"--body", "should fail",
	)
	if code == 0 {
		t.Fatal("expected non-zero exit for missing --to parent")
	}
	if !strings.Contains(errOut, "#999") {
		t.Fatalf("expected error mentioning #999, got %q", errOut)
	}

	// Mutually exclusive body flags
	code, _, _ = execCLI(t, "stdin text",
		"post", "--dir", dir,
		"--author", "tester",
		"--topic", "t",
		"--title", "bad",
		"--body", "inline text",
		"--stdin",
	)
	if code == 0 {
		t.Fatal("expected non-zero exit when multiple body flags are provided")
	}

	// Missing body
	code, _, _ = execCLI(t, "",
		"post", "--dir", dir,
		"--author", "tester",
		"--topic", "t",
		"--title", "no body",
	)
	if code == 0 {
		t.Fatal("expected non-zero exit when body is omitted")
	}

	// BOARD_DIR fallback
	t.Setenv("BOARD_DIR", dir)
	code, out, errOut := execCLI(t, "",
		"post",
		"--author", "env-user",
		"--topic", "env-topic",
		"--title", "Env Post",
		"--body", "Posted via BOARD_DIR.",
	)
	if code != 0 {
		t.Fatalf("post via BOARD_DIR failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "POSTED #1 topic=env-topic author=env-user") {
		t.Fatalf("unexpected BOARD_DIR output: %q", out)
	}
}

func TestStaleLockRecovery(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, lockFileName)
	if err := os.WriteFile(lockPath, []byte("pid=99999\n"), 0o600); err != nil {
		t.Fatalf("create stale lock: %v", err)
	}
	oldTime := time.Now().Add(-20 * time.Second)
	if err := os.Chtimes(lockPath, oldTime, oldTime); err != nil {
		t.Fatalf("backdate stale lock: %v", err)
	}

	store := NewStore(dir)
	store.StaleLockTimeout = 100 * time.Millisecond
	store.LockAcquireTimeout = 5 * time.Second

	msg, err := store.Post(PostInput{
		Author: "recovery-bot",
		Topic:  "locking",
		Title:  "After Stale Lock",
		Body:   "Stale lock was reclaimed cleanly.",
	})
	if err != nil {
		t.Fatalf("post after stale lock failed: %v", err)
	}
	if msg.ID != 1 {
		t.Fatalf("expected ID 1, got %d", msg.ID)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected lockfile to be removed after post, err=%v", err)
	}
}

func TestConcurrentStress(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	root, err := store.Post(PostInput{
		Author: "seed",
		Topic:  "stress",
		Title:  "Concurrent Root",
		Body:   "Base thread for concurrent stress test.",
	})
	if err != nil {
		t.Fatalf("seed post failed: %v", err)
	}

	const workers = 12
	const opsPerWorker = 8
	expectedTotal := 1 + workers*opsPerWorker

	errCh := make(chan error, workers*opsPerWorker)
	var wg sync.WaitGroup
	start := make(chan struct{})

	for w := 0; w < workers; w++ {
		workerID := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			author := fmt.Sprintf("worker-%02d", workerID)
			for i := 0; i < opsPerWorker; i++ {
				if i%2 == 0 {
					marker := fmt.Sprintf("POST-W%02d-I%02d", workerID, i)
					_, pErr := store.Post(PostInput{
						Author: author,
						Topic:  fmt.Sprintf("topic-%d", workerID%3),
						Title:  marker,
						Body:   "Body for " + marker,
					})
					if pErr != nil {
						errCh <- fmt.Errorf("%s post: %w", marker, pErr)
					}
				} else {
					marker := fmt.Sprintf("REPLY-W%02d-I%02d", workerID, i)
					_, rErr := store.Reply(ReplyInput{
						ParentID: root.ID,
						Author:   author,
						Body:     "Body for " + marker,
					})
					if rErr != nil {
						errCh <- fmt.Errorf("%s reply: %w", marker, rErr)
					}
				}
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errCh)

	for opErr := range errCh {
		t.Errorf("concurrent operation error: %v", opErr)
	}

	raw, err := os.ReadFile(filepath.Join(dir, messagesFileName))
	if err != nil {
		t.Fatalf("read messages.json: %v", err)
	}
	var msgs []Message
	if err := json.Unmarshal(raw, &msgs); err != nil {
		t.Fatalf("invalid messages.json: %v", err)
	}
	if len(msgs) != expectedTotal {
		t.Fatalf("lost updates: got %d messages, want %d", len(msgs), expectedTotal)
	}

	seen := make(map[int]bool, len(msgs))
	for idx, msg := range msgs {
		if seen[msg.ID] {
			t.Fatalf("duplicate ID #%d", msg.ID)
		}
		seen[msg.ID] = true
		wantID := idx + 1
		if msg.ID != wantID {
			t.Fatalf("non-contiguous monotonic ID at index %d: got #%d, want #%d", idx, msg.ID, wantID)
		}
	}

	mdRaw, err := os.ReadFile(filepath.Join(dir, markdownFileName))
	if err != nil {
		t.Fatalf("read BOARD.md: %v", err)
	}
	md := string(mdRaw)
	for _, msg := range msgs {
		needle := fmt.Sprintf("#%d", msg.ID)
		if !strings.Contains(md, needle) {
			t.Fatalf("BOARD.md missing ID %s", needle)
		}
		if !strings.Contains(md, msg.Body) {
			t.Fatalf("BOARD.md missing body %q", msg.Body)
		}
	}
}
