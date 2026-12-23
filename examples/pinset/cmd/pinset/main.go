package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"example.com/pinset/internal/adapter"
	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/pinset"
)

var (
	_ pinset.Refs  = (*adapter.GitRefs)(nil)
	_ pinset.Log   = (*adapter.FSLog)(nil)
	_ pinset.Files = (*adapter.FSFiles)(nil)
)

const currentSessionFile = "current"

type currentLog struct {
	dir string
	log *adapter.FSLog
}

func (c *currentLog) Save(s domain.Session) error {
	if err := c.log.Save(s); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(c.dir, currentSessionFile), []byte(s.ID+"\n"))
}

func (c *currentLog) Append(r domain.Record) error { return c.log.Append(r) }

func (c *currentLog) Load(id string) (domain.Journal, error) { return c.log.Load(id) }

func (c *currentLog) loadCurrent() (domain.Session, bool, error) {
	raw, err := os.ReadFile(filepath.Join(c.dir, currentSessionFile))
	if errors.Is(err, os.ErrNotExist) {
		return domain.Session{}, false, nil
	}
	if err != nil {
		return domain.Session{}, false, err
	}
	id := strings.TrimSpace(string(raw))
	if id == "" {
		return domain.Session{}, false, nil
	}
	s, err := c.log.LoadSession(id)
	if errors.Is(err, adapter.ErrSessionNotFound) {
		return domain.Session{}, false, nil
	}
	if err != nil {
		return domain.Session{}, false, err
	}
	return s, true, nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "current-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		return errors.Join(err, tmp.Close(), os.Remove(tmpPath))
	}
	if err := tmp.Sync(); err != nil {
		return errors.Join(err, tmp.Close(), os.Remove(tmpPath))
	}
	if err := tmp.Close(); err != nil {
		return errors.Join(err, os.Remove(tmpPath))
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return errors.Join(err, os.Remove(tmpPath))
	}
	return nil
}

func main() {
	stateDir := strings.TrimSpace(os.Getenv("PINSET_DIR"))
	if stateDir == "" {
		stateDir = ".pinset"
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "pinset: create state dir %s: %v\n", stateDir, err)
		os.Exit(exitError)
	}
	unlock, err := adapter.AcquireLock(stateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pinset: acquire lock: %v\n", err)
		os.Exit(exitError)
	}

	log := &currentLog{dir: stateDir, log: adapter.NewFSLog(stateDir)}
	deps := Deps{
		Refs:         adapter.NewGitRefs(15 * time.Second),
		Log:          log,
		Files:        adapter.NewFSFiles(),
		LoadSession:  log.loadCurrent,
		CheckMirrors: adapter.CheckDistinctMirrors,
	}
	code := Run(os.Args[1:], os.Stdout, os.Stderr, deps)
	if uerr := unlock(); uerr != nil {
		fmt.Fprintf(os.Stderr, "pinset: release lock: %v\n", uerr)
		if code == exitOK {
			code = exitError
		}
	}
	os.Exit(code)
}
