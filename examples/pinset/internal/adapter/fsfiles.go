package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"example.com/pinset/internal/domain"
)

// FSFiles implements Windows-safe manifest staging, SHA-256 observation, and two-rename publish
// and rollback without symlinks.
type FSFiles struct{}

// NewFSFiles creates an FSFiles adapter.
func NewFSFiles() *FSFiles {
	return &FSFiles{}
}

// Observe computes the SHA-256 hex digest of Live, Staged, and Backup.
// A missing file yields an empty digest string rather than an error.
func (f *FSFiles) Observe(p domain.Paths) (domain.ManifestSeen, error) {
	live, err := fileDigest(p.Live)
	if err != nil {
		return domain.ManifestSeen{Live: "", Staged: "", Backup: ""}, err
	}
	staged, err := fileDigest(p.Staged)
	if err != nil {
		return domain.ManifestSeen{Live: "", Staged: "", Backup: ""}, err
	}
	backup, err := fileDigest(p.Backup)
	if err != nil {
		return domain.ManifestSeen{Live: "", Staged: "", Backup: ""}, err
	}
	return domain.ManifestSeen{
		Live:   live,
		Staged: staged,
		Backup: backup,
	}, nil
}

// Stage atomically writes body to path and returns its SHA-256 hex digest.
// If Stage returns an error, path is unchanged.
func (f *FSFiles) Stage(path, body string) (string, error) {
	if path == "" {
		return "", errors.New("stage path is empty")
	}
	data := []byte(body)
	if err := writeFileAtomic(path, data); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// Discard removes path idempotently. A missing file is not an error.
func (f *FSFiles) Discard(path string) error {
	if path == "" {
		return nil
	}
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("discard %q: %w", path, err)
	}
	return nil
}

// Rename atomically moves from to to. If it returns an error, neither path changed.
func (f *FSFiles) Rename(from, to string) error {
	if from == "" || to == "" {
		return errors.New("rename requires non-empty source and destination")
	}
	if _, err := os.Stat(from); err != nil {
		return fmt.Errorf("rename source %q: %w", from, err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return fmt.Errorf("rename dest dir: %w", err)
	}
	if err := os.Rename(from, to); err != nil {
		return fmt.Errorf("rename %q -> %q: %w", from, to, err)
	}
	return nil
}

// RenameBack undoes Rename(from, to) by moving to back to from.
func (f *FSFiles) RenameBack(from, to string) error {
	if from == "" || to == "" {
		return errors.New("rename-back requires non-empty paths")
	}
	if err := os.MkdirAll(filepath.Dir(from), 0o755); err != nil {
		return fmt.Errorf("rename-back dir: %w", err)
	}
	if err := os.Rename(to, from); err != nil {
		return fmt.Errorf("rename-back %q -> %q: %w", to, from, err)
	}
	return nil
}

func fileDigest(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("open %q: %w", path, err)
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, f)
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", fmt.Errorf("hash %q: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeFileAtomic(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".pinset-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func(cause error) error {
		rmErr := os.Remove(tmpPath)
		if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return errors.Join(cause, rmErr)
		}
		return cause
	}

	_, writeErr := tmp.Write(data)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return cleanup(fmt.Errorf("write temp file: %w", err))
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return cleanup(fmt.Errorf("atomic rename to %q: %w", dst, err))
	}
	return nil
}
