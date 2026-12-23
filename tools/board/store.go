package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultDir         = ".board"
	messagesFileName   = "messages.json"
	markdownFileName   = "BOARD.md"
	lockFileName       = ".lock"
	staleLockTimeout   = 15 * time.Second
	lockAcquireTimeout = 30 * time.Second
	maxRenameAttempts  = 15
	initialBackoff     = 5 * time.Millisecond
	maxBackoff         = 100 * time.Millisecond
)

type boardError string

func (e boardError) Error() string {
	return string(e)
}

const (
	errLockTimeout    = boardError("timed out acquiring board lock")
	errParentNotFound = boardError("parent message not found")
	errMessageMissing = boardError("message not found")
	errEmptyAuthor    = boardError("author is required")
	errEmptyTopic     = boardError("topic is required")
	errEmptyTitle     = boardError("title is required")
	errEmptyBody      = boardError("body is required")
	errInvalidID      = boardError("id must be a positive integer")
)

// Message represents a top-level post or reply stored in messages.json.
type Message struct {
	ID        int    `json:"id"`
	ParentID  int    `json:"parent_id,omitempty"`
	RootID    int    `json:"root_id,omitempty"`
	Topic     string `json:"topic"`
	Title     string `json:"title,omitempty"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

// PostInput holds parameters for creating a new top-level post.
type PostInput struct {
	Author string
	Topic  string
	Title  string
	Body   string
}

// ReplyInput holds parameters for appending a reply to an existing message.
type ReplyInput struct {
	ParentID int
	Author   string
	Body     string
}

// ThreadSummary summarizes a top-level post and its replies for list output.
type ThreadSummary struct {
	Root       Message
	ReplyCount int
	LatestAt   string
}

// BoardStatus aggregates counts across the bulletin board.
type BoardStatus struct {
	TotalPosts   int
	TotalReplies int
	LatestID     int
	ByTopic      map[string]int
	ByAuthor     map[string]int
}

// Store manages locked JSON persistence and live Markdown rendering in a directory.
type Store struct {
	Dir                string
	StaleLockTimeout   time.Duration
	LockAcquireTimeout time.Duration
}

// NewStore returns a Store targeting dir with default locking timeouts.
func NewStore(dir string) Store {
	if strings.TrimSpace(dir) == "" {
		dir = defaultDir
	}
	return Store{
		Dir:                dir,
		StaleLockTimeout:   staleLockTimeout,
		LockAcquireTimeout: lockAcquireTimeout,
	}
}

func (s Store) messagesPath() string {
	return filepath.Join(s.Dir, messagesFileName)
}

func (s Store) markdownPath() string {
	return filepath.Join(s.Dir, markdownFileName)
}

func (s Store) lockPath() string {
	return filepath.Join(s.Dir, lockFileName)
}

func (s Store) staleTimeout() time.Duration {
	if s.StaleLockTimeout > 0 {
		return s.StaleLockTimeout
	}
	return staleLockTimeout
}

func (s Store) acquireTimeout() time.Duration {
	if s.LockAcquireTimeout > 0 {
		return s.LockAcquireTimeout
	}
	return lockAcquireTimeout
}

// Post creates a new top-level post, persists messages.json, and regenerates BOARD.md.
func (s Store) Post(in PostInput) (Message, error) {
	author := strings.TrimSpace(in.Author)
	topic := strings.TrimSpace(in.Topic)
	title := strings.TrimSpace(in.Title)
	body := strings.TrimSpace(in.Body)
	if author == "" {
		return Message{}, errEmptyAuthor
	}
	if topic == "" {
		return Message{}, errEmptyTopic
	}
	if title == "" {
		return Message{}, errEmptyTitle
	}
	if body == "" {
		return Message{}, errEmptyBody
	}

	var created Message
	err := s.withLock(func() error {
		msgs, loadErr := s.loadMessagesUnlocked()
		if loadErr != nil {
			return loadErr
		}
		nextID := nextMessageID(msgs)
		created = Message{
			ID:        nextID,
			ParentID:  0,
			RootID:    nextID,
			Topic:     topic,
			Title:     title,
			Author:    author,
			Body:      body,
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		}
		msgs = append(msgs, created)
		return s.persistUnlocked(msgs)
	})
	if err != nil {
		return Message{}, err
	}
	return created, nil
}

// Reply appends a reply referencing ParentID, inherits its topic, and regenerates BOARD.md.
func (s Store) Reply(in ReplyInput) (Message, error) {
	if in.ParentID <= 0 {
		return Message{}, fmt.Errorf("%w: %d", errInvalidID, in.ParentID)
	}
	author := strings.TrimSpace(in.Author)
	body := strings.TrimSpace(in.Body)
	if author == "" {
		return Message{}, errEmptyAuthor
	}
	if body == "" {
		return Message{}, errEmptyBody
	}

	var created Message
	err := s.withLock(func() error {
		msgs, loadErr := s.loadMessagesUnlocked()
		if loadErr != nil {
			return loadErr
		}
		byID := indexMessages(msgs)
		parent, ok := byID[in.ParentID]
		if !ok {
			return fmt.Errorf("%w: #%d", errParentNotFound, in.ParentID)
		}
		rootID := resolveRootID(parent, byID)
		nextID := nextMessageID(msgs)
		created = Message{
			ID:        nextID,
			ParentID:  parent.ID,
			RootID:    rootID,
			Topic:     parent.Topic,
			Title:     "",
			Author:    author,
			Body:      body,
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		}
		msgs = append(msgs, created)
		return s.persistUnlocked(msgs)
	})
	if err != nil {
		return Message{}, err
	}
	return created, nil
}

// LoadMessages reads all stored messages sorted by ascending ID.
// If the board directory or messages.json does not exist yet, it returns an empty slice.
func (s Store) LoadMessages() ([]Message, error) {
	msgs, err := s.loadMessagesUnlocked()
	if err != nil {
		return nil, err
	}
	return msgs, nil
}

func (s Store) loadMessagesUnlocked() ([]Message, error) {
	data, err := os.ReadFile(s.messagesPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Message{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", s.messagesPath(), err)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return []Message{}, nil
	}
	var msgs []Message
	if err := json.Unmarshal(trimmed, &msgs); err != nil {
		return nil, fmt.Errorf("parse %s: %w", s.messagesPath(), err)
	}
	sort.Slice(msgs, func(i, j int) bool {
		return msgs[i].ID < msgs[j].ID
	})
	return msgs, nil
}

func (s Store) persistUnlocked(msgs []Message) error {
	encoded, err := json.MarshalIndent(msgs, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal messages: %w", err)
	}
	encoded = append(encoded, '\n')
	if err := atomicWriteFile(s.Dir, s.messagesPath(), encoded); err != nil {
		return fmt.Errorf("write %s: %w", s.messagesPath(), err)
	}
	md := RenderMarkdown(msgs)
	if err := atomicWriteFile(s.Dir, s.markdownPath(), []byte(md)); err != nil {
		return fmt.Errorf("write %s: %w", s.markdownPath(), err)
	}
	return nil
}

func (s Store) withLock(fn func() error) (retErr error) {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return fmt.Errorf("create board dir %s: %w", s.Dir, err)
	}
	lockPath := s.lockPath()
	deadline := time.Now().Add(s.acquireTimeout())
	backoff := initialBackoff
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	staleLimit := s.staleTimeout()

	acquired := false
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			content := fmt.Sprintf("pid=%d time=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
			if _, wErr := f.WriteString(content); wErr != nil {
				closeErr := f.Close()
				remErr := os.Remove(lockPath)
				return combineErrors(fmt.Errorf("write lockfile: %w", wErr), closeErr, remErr)
			}
			if closeErr := f.Close(); closeErr != nil {
				remErr := os.Remove(lockPath)
				return combineErrors(fmt.Errorf("close lockfile: %w", closeErr), remErr)
			}
			acquired = true
			break
		}
		if !errors.Is(err, os.ErrExist) && !isTransientWindowsErr(err) {
			return fmt.Errorf("acquire lockfile %s: %w", lockPath, err)
		}

		if info, statErr := os.Stat(lockPath); statErr == nil {
			if time.Since(info.ModTime()) > staleLimit {
				if remErr := os.Remove(lockPath); remErr == nil || errors.Is(remErr, os.ErrNotExist) {
					continue
				}
			}
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %s", errLockTimeout, lockPath)
		}
		jitter := time.Duration(rng.Int63n(int64(backoff/2) + 1))
		time.Sleep(backoff + jitter)
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}

	defer func() {
		if !acquired {
			return
		}
		if remErr := os.Remove(lockPath); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
			if retErr == nil {
				retErr = fmt.Errorf("release lockfile %s: %w", lockPath, remErr)
			}
		}
	}()

	return fn()
}

func atomicWriteFile(dir, targetPath string, data []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if !cleanupTmp {
			return
		}
		if remErr := os.Remove(tmpPath); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
			// Best-effort cleanup of abandoned temp file after earlier error.
			_ = remErr
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		closeErr := tmp.Close()
		return combineErrors(fmt.Errorf("write temp file: %w", err), closeErr)
	}
	if err := tmp.Sync(); err != nil {
		closeErr := tmp.Close()
		return combineErrors(fmt.Errorf("sync temp file: %w", err), closeErr)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	backoff := initialBackoff
	var lastErr error
	for attempt := 0; attempt < maxRenameAttempts; attempt++ {
		if err := os.Rename(tmpPath, targetPath); err == nil {
			cleanupTmp = false
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(backoff)
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
	return fmt.Errorf("rename %s -> %s: %w", tmpPath, targetPath, lastErr)
}

func isTransientWindowsErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "access is denied") ||
		strings.Contains(msg, "being used by another process") ||
		strings.Contains(msg, "sharing violation")
}

func combineErrors(primary error, extras ...error) error {
	var all []error
	if primary != nil {
		all = append(all, primary)
	}
	for _, extra := range extras {
		if extra != nil {
			all = append(all, extra)
		}
	}
	return errors.Join(all...)
}

func nextMessageID(msgs []Message) int {
	maxID := 0
	for _, msg := range msgs {
		if msg.ID > maxID {
			maxID = msg.ID
		}
	}
	return maxID + 1
}

func indexMessages(msgs []Message) map[int]Message {
	byID := make(map[int]Message, len(msgs))
	for _, msg := range msgs {
		byID[msg.ID] = msg
	}
	return byID
}

func resolveRootID(msg Message, byID map[int]Message) int {
	if msg.RootID > 0 {
		return msg.RootID
	}
	curr := msg
	visited := make(map[int]bool)
	for curr.ParentID > 0 && !visited[curr.ID] {
		visited[curr.ID] = true
		parent, ok := byID[curr.ParentID]
		if !ok {
			return curr.ID
		}
		curr = parent
	}
	return curr.ID
}

func replyDepth(msg Message, byID map[int]Message) int {
	depth := 0
	curr := msg
	visited := make(map[int]bool)
	for curr.ParentID > 0 && !visited[curr.ID] {
		visited[curr.ID] = true
		depth++
		parent, ok := byID[curr.ParentID]
		if !ok {
			break
		}
		curr = parent
	}
	return depth
}

// SummarizeThreads returns top-level post summaries, optionally filtered by topic.
func SummarizeThreads(msgs []Message, topicFilter string) []ThreadSummary {
	byID := indexMessages(msgs)
	rootIdx := make(map[int]int)
	var summaries []ThreadSummary

	for _, msg := range msgs {
		if msg.ParentID != 0 {
			continue
		}
		if topicFilter != "" && msg.Topic != topicFilter {
			continue
		}
		rootIdx[msg.ID] = len(summaries)
		summaries = append(summaries, ThreadSummary{
			Root:       msg,
			ReplyCount: 0,
			LatestAt:   msg.CreatedAt,
		})
	}

	for _, msg := range msgs {
		if msg.ParentID == 0 {
			continue
		}
		rootID := resolveRootID(msg, byID)
		idx, ok := rootIdx[rootID]
		if !ok {
			continue
		}
		summaries[idx].ReplyCount++
		if msg.CreatedAt > summaries[idx].LatestAt {
			summaries[idx].LatestAt = msg.CreatedAt
		}
	}
	return summaries
}

// ComputeStatus calculates post/reply totals and per-topic / per-author counts.
func ComputeStatus(msgs []Message) BoardStatus {
	status := BoardStatus{
		TotalPosts:   0,
		TotalReplies: 0,
		LatestID:     0,
		ByTopic:      make(map[string]int),
		ByAuthor:     make(map[string]int),
	}
	for _, msg := range msgs {
		if msg.ParentID == 0 {
			status.TotalPosts++
		} else {
			status.TotalReplies++
		}
		if msg.ID > status.LatestID {
			status.LatestID = msg.ID
		}
		status.ByTopic[msg.Topic]++
		status.ByAuthor[msg.Author]++
	}
	return status
}

func sortedMapKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
