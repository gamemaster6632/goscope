package adapter_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/pinset/internal/adapter"
	"example.com/pinset/internal/domain"
)

func runGitHelper(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=pinset",
		"GIT_AUTHOR_EMAIL=pinset@example.com",
		"GIT_COMMITTER_NAME=pinset",
		"GIT_COMMITTER_EMAIL=pinset@example.com",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v in %s: %v (%s)", args, dir, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String())
}

func makeBareMirror(t *testing.T, dir string, initRef bool) (oldOID, newOID domain.OID) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	runGitHelper(t, dir, "init", "--bare")
	cmd := exec.Command("git", "mktree")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader("")
	treeBytes, err := cmd.Output()
	if err != nil {
		t.Fatalf("git mktree: %v", err)
	}
	tree := strings.TrimSpace(string(treeBytes))
	c1 := runGitHelper(t, dir, "commit-tree", tree, "-m", "v1")
	c2 := runGitHelper(t, dir, "commit-tree", tree, "-p", c1, "-m", "v2")
	if initRef {
		runGitHelper(t, dir, "update-ref", "refs/pinset/current", c1)
	}
	return domain.OID(c1), domain.OID(c2)
}

func TestGitRefsParallelMirrorsAndCAS(t *testing.T) {
	tmp := t.TempDir()
	const n = 4
	var repos [domain.MaxPins]string
	var oldOIDs, newOIDs [n]domain.OID

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			d := filepath.Join(tmp, fmt.Sprintf("mirror-%d.git", i))
			repos[i] = d
			oldOIDs[i], newOIDs[i] = makeBareMirror(t, d, true)
		}(i)
	}
	wg.Wait()

	mirrors := domain.Mirrors{Repos: repos, Ref: "refs/pinset/current", N: n}
	if err := adapter.CheckDistinctMirrors(mirrors); err != nil {
		t.Fatalf("CheckDistinctMirrors on distinct repos: %v", err)
	}

	refs := adapter.NewGitRefs(5 * time.Second)
	heads, err := refs.Observe(mirrors)
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	for i := 0; i < n; i++ {
		if !heads[i].Readable || heads[i].OID != oldOIDs[i] {
			t.Fatalf("mirror %d initial = %+v, want readable %s", i, heads[i], oldOIDs[i])
		}
	}

	// Advance all 4 mirrors.
	for i := 0; i < n; i++ {
		pin := domain.Pin{Repo: repos[i], Ref: mirrors.Ref, Old: oldOIDs[i], New: newOIDs[i]}
		if out := refs.Advance(pin); out != domain.OutcomeDone {
			t.Fatalf("Advance(%d) = %v, want Done", i, out)
		}
		// Second Advance with stale Old must be Rejected via CAS.
		if out := refs.Advance(pin); out != domain.OutcomeRejected {
			t.Fatalf("stale Advance(%d) = %v, want Rejected", i, out)
		}
	}

	heads, err = refs.Observe(mirrors)
	if err != nil {
		t.Fatalf("Observe after advance: %v", err)
	}
	for i := 0; i < n; i++ {
		if !heads[i].Readable || heads[i].OID != newOIDs[i] {
			t.Fatalf("mirror %d after advance = %+v, want %s", i, heads[i], newOIDs[i])
		}
	}

	// Restore in reverse order; stale Restore must be Rejected.
	for i := n - 1; i >= 0; i-- {
		pin := domain.Pin{Repo: repos[i], Ref: mirrors.Ref, Old: oldOIDs[i], New: newOIDs[i]}
		if out := refs.Restore(pin); out != domain.OutcomeDone {
			t.Fatalf("Restore(%d) = %v, want Done", i, out)
		}
		if out := refs.Restore(pin); out != domain.OutcomeRejected {
			t.Fatalf("stale Restore(%d) = %v, want Rejected", i, out)
		}
	}
}

func TestGitRefsEmptyInitialRefAndUnreadableMirror(t *testing.T) {
	tmp := t.TempDir()
	goodDir := filepath.Join(tmp, "empty-ref.git")
	_, newOID := makeBareMirror(t, goodDir, false)
	missingDir := filepath.Join(tmp, "does-not-exist.git")

	mirrors := domain.Mirrors{
		Repos: [domain.MaxPins]string{goodDir, missingDir},
		Ref:   "refs/pinset/current",
		N:     2,
	}
	refs := adapter.NewGitRefs(5 * time.Second)
	heads, err := refs.Observe(mirrors)
	if err != nil {
		t.Fatalf("Observe must not error on unreadable mirror: %v", err)
	}
	if !heads[0].Readable || heads[0].OID != "" {
		t.Fatalf("mirror 0 = %+v, want Readable=true OID=\"\"", heads[0])
	}
	if heads[1].Readable {
		t.Fatalf("missing mirror 1 = %+v, want Readable=false", heads[1])
	}

	pin := domain.Pin{Repo: goodDir, Ref: mirrors.Ref, Old: "", New: newOID}
	if out := refs.Advance(pin); out != domain.OutcomeDone {
		t.Fatalf("first-release Advance = %v, want Done", out)
	}
	if out := refs.Restore(pin); out != domain.OutcomeDone {
		t.Fatalf("first-release Restore (delete ref) = %v, want Done", out)
	}
	heads, err = refs.Observe(domain.Mirrors{Repos: [domain.MaxPins]string{goodDir}, Ref: mirrors.Ref, N: 1})
	if err != nil || !heads[0].Readable || heads[0].OID != "" {
		t.Fatalf("after first-release Restore: heads[0]=%+v err=%v", heads[0], err)
	}
}

func TestGitRefsTimeoutReturnsUnknown(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo.git")
	oldOID, newOID := makeBareMirror(t, repoDir, true)

	// Compile a tiny sleeper binary to deterministically trigger context deadline exceeded.
	helperDir := filepath.Join(tmp, "slowgit")
	if err := os.MkdirAll(helperDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(helperDir, "main.go")
	if err := os.WriteFile(src, []byte("package main\nimport \"time\"\nfunc main() { time.Sleep(2 * time.Second) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	binName := "slowgit"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(helperDir, binName)
	build := exec.Command("go", "build", "-o", binPath, src)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build slowgit: %v\n%s", err, out)
	}

	refs := &adapter.GitRefs{
		Timeout: 80 * time.Millisecond,
		GitBin:  binPath,
	}
	out := refs.Advance(domain.Pin{Repo: repoDir, Ref: "refs/pinset/current", Old: oldOID, New: newOID})
	if out != domain.OutcomeUnknown {
		t.Fatalf("timed-out Advance = %v, want OutcomeUnknown", out)
	}
}

func TestCheckDistinctMirrorsRejectsAliases(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "Mirror-Alpha.git")
	makeBareMirror(t, repo, true)

	// Same path via relative dot-dot spelling (works on all OSes).
	dotAlias := filepath.Join(tmp, "sub", "..", "Mirror-Alpha.git")
	if err := os.MkdirAll(filepath.Join(tmp, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	mDot := domain.Mirrors{
		Repos: [domain.MaxPins]string{repo, dotAlias},
		Ref:   "refs/pinset/current",
		N:     2,
	}
	if err := adapter.CheckDistinctMirrors(mDot); !errors.Is(err, adapter.ErrDuplicateMirror) {
		t.Fatalf("dot-dot alias err = %v, want ErrDuplicateMirror", err)
	}

	// Case-folded spelling on Windows (and macOS case-insensitive FS).
	if runtime.GOOS == "windows" {
		lowerAlias := filepath.Join(tmp, "mirror-alpha.git")
		mCase := domain.Mirrors{
			Repos: [domain.MaxPins]string{repo, lowerAlias},
			Ref:   "refs/pinset/current",
			N:     2,
		}
		if err := adapter.CheckDistinctMirrors(mCase); !errors.Is(err, adapter.ErrDuplicateMirror) {
			t.Fatalf("Windows case-aliased mirror err = %v, want ErrDuplicateMirror", err)
		}
	}
}

func TestAcquireLockExclusiveContention(t *testing.T) {
	dir := t.TempDir()
	unlock1, err := adapter.AcquireLock(dir)
	if err != nil {
		t.Fatalf("first AcquireLock: %v", err)
	}
	// Second concurrent lock must fail immediately with ErrLocked.
	unlock2, err := adapter.AcquireLock(dir)
	if !errors.Is(err, adapter.ErrLocked) {
		if unlock2 != nil {
			if uErr := unlock2(); uErr != nil {
				t.Errorf("cleanup unlock2: %v", uErr)
			}
		}
		t.Fatalf("second AcquireLock err = %v, want ErrLocked", err)
	}
	if err := unlock1(); err != nil {
		t.Fatalf("unlock1: %v", err)
	}
	// Re-acquiring after release must succeed.
	unlock3, err := adapter.AcquireLock(dir)
	if err != nil {
		t.Fatalf("AcquireLock after release: %v", err)
	}
	if err := unlock3(); err != nil {
		t.Fatalf("unlock3: %v", err)
	}
}

func TestFSLogSaveAppendLoadAndTornDetection(t *testing.T) {
	dir := t.TempDir()
	log1 := adapter.NewFSLog(dir)

	want := domain.Session{
		ID:        "sess-42",
		State:     domain.StatePlanned,
		Cause:     domain.CauseNone,
		Mirrors:   domain.Mirrors{Repos: [domain.MaxPins]string{"r0", "r1"}, Ref: "refs/pinset/current", N: 2},
		Pins:      [domain.MaxPins]domain.Pin{{Repo: "r0", Ref: "refs/pinset/current", Old: "aaa", New: "bbb"}},
		Paths:     domain.Paths{Live: "live", Staged: "staged", Backup: "backup-sess-42"},
		OldDigest: "oldhex",
		NewDigest: "newhex",
	}
	if err := log1.Save(want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := log1.LoadSession("sess-42")
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if got != want {
		t.Fatalf("LoadSession mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Empty journal before first Append is not torn.
	jEmpty, err := log1.Load("sess-42")
	if err != nil || jEmpty.Len() != 0 || jEmpty.Torn() {
		t.Fatalf("empty Load = len:%d torn:%v err:%v", jEmpty.Len(), jEmpty.Torn(), err)
	}

	if err := log1.Append(domain.Record{SessionID: "sess-42", Op: domain.OpAdvance, Index: 0, Mark: domain.MarkIntent}); err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	// Simulate process restart with a fresh FSLog instance: Seq must continue monotonically at 2.
	log2 := adapter.NewFSLog(dir)
	if err := log2.Append(domain.Record{SessionID: "sess-42", Op: domain.OpAdvance, Index: 0, Mark: domain.MarkAck}); err != nil {
		t.Fatalf("Append 2 after restart: %v", err)
	}

	j, err := log2.Load("sess-42")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if j.Torn() || j.Len() != 2 || j.At(0).Seq != 1 || j.At(1).Seq != 2 {
		t.Fatalf("unexpected journal: len=%d torn=%v rec0=%+v rec1=%+v", j.Len(), j.Torn(), j.At(0), j.At(1))
	}

	// Simulate a power-loss torn tail (partial JSON without trailing newline).
	f, err := os.OpenFile(log2.JournalPath("sess-42"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, wErr := f.WriteString(`{"session_id":"sess-42","seq":3,"op":0`)
	if err := errors.Join(wErr, f.Close()); err != nil {
		t.Fatal(err)
	}

	jTorn, err := log2.Load("sess-42")
	if err != nil {
		t.Fatalf("Load torn: %v", err)
	}
	if !jTorn.Torn() || jTorn.Len() != 2 {
		t.Fatalf("expected Torn=true with 2 intact records, got torn=%v len=%d", jTorn.Torn(), jTorn.Len())
	}
}

func TestFSFilesTwoRenamePublishAndRenameBack(t *testing.T) {
	dir := t.TempDir()
	files := adapter.NewFSFiles()
	paths := domain.Paths{
		Live:   filepath.Join(dir, "manifest.live"),
		Staged: filepath.Join(dir, "manifest.staged"),
		Backup: filepath.Join(dir, "manifest.backup-s1"),
	}

	// Seed initial live manifest.
	oldDigest, err := files.Stage(paths.Live, "v1-manifest\n")
	if err != nil {
		t.Fatalf("seed live: %v", err)
	}
	newDigest, err := files.Stage(paths.Staged, "v2-manifest\n")
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if oldDigest == "" || newDigest == "" || oldDigest == newDigest {
		t.Fatalf("unexpected digests: old=%q new=%q", oldDigest, newDigest)
	}

	seen, err := files.Observe(paths)
	if err != nil {
		t.Fatalf("Observe initial: %v", err)
	}
	if seen.Live != oldDigest || seen.Staged != newDigest || seen.Backup != "" {
		t.Fatalf("initial seen = %+v", seen)
	}

	// Two-rename publish: live -> backup, then staged -> live.
	if err := files.Rename(paths.Live, paths.Backup); err != nil {
		t.Fatalf("Rename live->backup: %v", err)
	}
	if err := files.Rename(paths.Staged, paths.Live); err != nil {
		t.Fatalf("Rename staged->live: %v", err)
	}
	seen, err = files.Observe(paths)
	if err != nil {
		t.Fatalf("Observe published: %v", err)
	}
	if seen.Live != newDigest || seen.Staged != "" || seen.Backup != oldDigest {
		t.Fatalf("published seen = %+v", seen)
	}

	// Reverse both renames via RenameBack(from, to).
	if err := files.RenameBack(paths.Staged, paths.Live); err != nil {
		t.Fatalf("RenameBack staged<-live: %v", err)
	}
	if err := files.RenameBack(paths.Live, paths.Backup); err != nil {
		t.Fatalf("RenameBack live<-backup: %v", err)
	}
	seen, err = files.Observe(paths)
	if err != nil {
		t.Fatalf("Observe restored: %v", err)
	}
	if seen.Live != oldDigest || seen.Staged != newDigest || seen.Backup != "" {
		t.Fatalf("restored seen = %+v", seen)
	}

	// Idempotent Discard.
	if err := files.Discard(paths.Staged); err != nil {
		t.Fatalf("first Discard: %v", err)
	}
	if err := files.Discard(paths.Staged); err != nil {
		t.Fatalf("idempotent Discard on missing file: %v", err)
	}
}
