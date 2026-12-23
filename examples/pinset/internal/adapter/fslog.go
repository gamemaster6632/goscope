package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"example.com/pinset/internal/domain"
)

var (
	// ErrLocked reports that another holder currently owns the workspace .pinset.lock file.
	ErrLocked = errors.New("workspace is locked by another pinset process")
	// ErrSessionNotFound reports that no persisted session snapshot exists for the requested ID.
	ErrSessionNotFound = errors.New("session not found")
	// ErrInvalidSessionID reports an empty or path-unsafe session identifier.
	ErrInvalidSessionID = errors.New("invalid session id")
)

// AcquireLock takes a non-blocking exclusive OS lock on `<dir>/.pinset.lock`.
// Both the CLI and crash/restart tests share this seam to enforce exclusive writer ownership.
func AcquireLock(dir string) (func() error, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	lockPath := filepath.Join(dir, ".pinset.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lockfile: %w", err)
	}
	if err := lockFile(f); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	var once sync.Once
	var unlockErr error
	return func() error {
		once.Do(func() {
			unlockErr = errors.Join(unlockFile(f), f.Close())
		})
		return unlockErr
	}, nil
}

// FSLog stores pinset session snapshots and append-only fsynced JSONL journals under Dir.
type FSLog struct {
	dir string
	mu  sync.Mutex
	seq map[string]int
}

// NewFSLog creates an FSLog backed by directory dir.
func NewFSLog(dir string) *FSLog {
	return &FSLog{
		dir: dir,
		mu:  sync.Mutex{},
		seq: make(map[string]int),
	}
}

// SessionPath returns the on-disk path of the session snapshot JSON file for id.
func (l *FSLog) SessionPath(id string) string {
	return filepath.Join(l.dir, id+".session.json")
}

// JournalPath returns the on-disk path of the append-only JSONL journal file for id.
func (l *FSLog) JournalPath(id string) string {
	return filepath.Join(l.dir, id+".journal.jsonl")
}

func validateSessionID(id string) error {
	if id == "" || strings.ContainsAny(id, `/\:*?"<>|`) || strings.Contains(id, "..") {
		return fmt.Errorf("%w: %q", ErrInvalidSessionID, id)
	}
	return nil
}

// Save atomically persists a session snapshot (temp file -> Sync -> Close -> Rename).
func (l *FSLog) Save(s domain.Session) error {
	if err := validateSessionID(s.ID); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(l.SessionPath(s.ID), data)
}

// LoadSession loads a previously saved session snapshot by ID.
func (l *FSLog) LoadSession(id string) (domain.Session, error) {
	var zero domain.Session
	if err := validateSessionID(id); err != nil {
		return zero, err
	}
	data, err := os.ReadFile(l.SessionPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return zero, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
		}
		return zero, fmt.Errorf("read session: %w", err)
	}
	var s domain.Session
	if err := json.Unmarshal(data, &s); err != nil {
		return zero, fmt.Errorf("unmarshal session: %w", err)
	}
	return s, nil
}

type journalWire struct {
	SessionID string      `json:"session_id"`
	Seq       int         `json:"seq"`
	Op        domain.Op   `json:"op"`
	Index     int         `json:"index"`
	Mark      domain.Mark `json:"mark"`
}

// Append assigns a monotonic sequence number to r, appends one JSONL line, and fsyncs it.
func (l *FSLog) Append(r domain.Record) error {
	if err := validateSessionID(r.SessionID); err != nil {
		return err
	}
	if err := os.MkdirAll(l.dir, 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	nextSeq, err := l.nextSeqLocked(r.SessionID)
	if err != nil {
		return err
	}
	wire := journalWire{
		SessionID: r.SessionID,
		Seq:       nextSeq,
		Op:        r.Op,
		Index:     r.Index,
		Mark:      r.Mark,
	}
	line, err := json.Marshal(wire)
	if err != nil {
		return fmt.Errorf("marshal record: %w", err)
	}
	line = append(line, '\n')

	f, err := os.OpenFile(l.JournalPath(r.SessionID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open journal: %w", err)
	}
	_, writeErr := f.Write(line)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("append journal: %w", err)
	}
	l.seq[r.SessionID] = nextSeq
	return nil
}

func (l *FSLog) nextSeqLocked(id string) (int, error) {
	if cur, ok := l.seq[id]; ok {
		return cur + 1, nil
	}
	j, err := l.loadFromDisk(id)
	if err != nil {
		return 0, err
	}
	maxSeq := 0
	for i := 0; i < j.Len(); i++ {
		if seq := j.At(i).Seq; seq > maxSeq {
			maxSeq = seq
		}
	}
	l.seq[id] = maxSeq
	return maxSeq + 1, nil
}

// Load reads the JSONL journal for session id into an immutable domain.Journal.
// Truncated lines, missing trailing newlines, invalid JSON, or out-of-order sequences mark Torn=true.
func (l *FSLog) Load(id string) (domain.Journal, error) {
	if err := validateSessionID(id); err != nil {
		return domain.NewJournal(nil, false), err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loadFromDisk(id)
}

func (l *FSLog) loadFromDisk(id string) (domain.Journal, error) {
	data, err := os.ReadFile(l.JournalPath(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return domain.NewJournal(nil, false), nil
		}
		return domain.NewJournal(nil, false), fmt.Errorf("read journal: %w", err)
	}
	if len(data) == 0 {
		return domain.NewJournal(nil, false), nil
	}

	torn := false
	if data[len(data)-1] != '\n' {
		torn = true
	}

	rawLines := bytes.Split(data, []byte{'\n'})
	// Drop the trailing empty element produced by a clean terminating newline.
	if len(rawLines) > 0 && len(rawLines[len(rawLines)-1]) == 0 {
		rawLines = rawLines[:len(rawLines)-1]
	}

	records := make([]domain.Record, 0, len(rawLines))
	prevSeq := 0
	for _, raw := range rawLines {
		trimmed := bytes.TrimSuffix(raw, []byte{'\r'})
		if len(trimmed) == 0 {
			torn = true
			continue
		}
		var w journalWire
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&w); err != nil {
			torn = true
			continue
		}
		// Reject trailing garbage on the same line.
		var extra any
		if err := dec.Decode(&extra); err == nil {
			torn = true
			continue
		}
		if !validRecord(id, w, prevSeq) {
			torn = true
			continue
		}
		prevSeq = w.Seq
		records = append(records, domain.Record{
			SessionID: w.SessionID,
			Seq:       w.Seq,
			Op:        w.Op,
			Index:     w.Index,
			Mark:      w.Mark,
		})
	}
	return domain.NewJournal(records, torn), nil
}

func validRecord(expectedID string, w journalWire, prevSeq int) bool {
	if w.SessionID != expectedID {
		return false
	}
	if w.Seq <= prevSeq {
		return false
	}
	if w.Index < domain.ManifestIndex || w.Index >= domain.MaxPins {
		return false
	}
	if !validOp(w.Op) || !validMark(w.Mark) {
		return false
	}
	return true
}

func validOp(op domain.Op) bool {
	switch op {
	case domain.OpAdvance, domain.OpRestore, domain.OpBackup, domain.OpPublish,
		domain.OpUnpublish, domain.OpUnbackup, domain.OpCommit, domain.OpRollback:
		return true
	}
	return false
}

func validMark(m domain.Mark) bool {
	switch m {
	case domain.MarkIntent, domain.MarkAck, domain.MarkRefused, domain.MarkUncertain:
		return true
	}
	return false
}
