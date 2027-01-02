// Copyright (c) Microsoft. All rights reserved.

package checkpoint

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
	"github.com/microsoft/agent-framework-go/workflow"
)

var _ Store[json.RawMessage] = (*FileSystemJSONStore)(nil)

// FileSystemJSONStore is a [Store] that persists checkpoints and their index
// as JSON files in a root directory.
//
// The caller must protect the root directory and its contents from untrusted
// writers. The store is primarily for local development; use it in production
// only when filesystem access controls enforce the application's trust
// boundary. See the Security section in the package overview.
//
// The store is intended for durable, process-exclusive checkpoint persistence.
// Instances are not safe for concurrent use by multiple
// goroutines without external synchronization. Call [FileSystemJSONStore.Close]
// when the store is no longer needed to release file handles and the process
// lock.
type FileSystemJSONStore struct {
	root            *os.Root
	indexFile       *os.File
	indexLock       *flock.Flock
	index           []indexEntry
	checkpointIndex map[workflow.CheckpointInfo]struct{}
}

// NewFileSystemJSONStore creates a [FileSystemJSONStore] that uses rootDir for
// checkpoint storage. The directory is created if it does not exist.
//
// An error is returned if rootDir cannot be created or resolved, if the store is
// already in use by another process, or if the existing index is corrupted.
// A torn or unterminated final record, as left behind by a crash between
// appends, is repaired on load instead.
func NewFileSystemJSONStore(rootDir string) (*FileSystemJSONStore, error) {
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return nil, fmt.Errorf("jsonstore: create root dir: %w", err)
	}
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("jsonstore: resolve root dir: %w", err)
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("jsonstore: open root: %w", err)
	}

	indexPath := filepath.Join(abs, "index.jsonl")
	indexLock := flock.New(indexPath + ".lock")
	locked, err := indexLock.TryLock()
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("jsonstore: lock store at %q: %w", abs, err)
	}
	if !locked {
		_ = root.Close()
		return nil, fmt.Errorf("jsonstore: store at %q is already in use", abs)
	}

	indexFile, err := root.OpenFile("index.jsonl", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		_ = indexLock.Unlock()
		_ = root.Close()
		return nil, fmt.Errorf("jsonstore: open index: %w", err)
	}

	store := &FileSystemJSONStore{
		root:            root,
		indexFile:       indexFile,
		indexLock:       indexLock,
		checkpointIndex: make(map[workflow.CheckpointInfo]struct{}),
	}
	if err := store.loadIndex(); err != nil {
		_ = indexFile.Close()
		_ = indexLock.Unlock()
		_ = root.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the store's index file handle and process-exclusive lock.
func (s *FileSystemJSONStore) Close() error {
	if s.indexFile == nil {
		return nil
	}
	closeErr := s.indexFile.Close()
	unlockErr := s.indexLock.Unlock()
	rootCloseErr := s.root.Close()
	s.indexFile = nil
	s.indexLock = nil
	if closeErr != nil {
		return closeErr
	}
	if unlockErr != nil {
		return unlockErr
	}
	return rootCloseErr
}

func (s *FileSystemJSONStore) checkOpen() error {
	if s.indexFile == nil {
		return fmt.Errorf("jsonstore: store at %q is closed", s.root.Name())
	}
	return nil
}

func validateSessionID(sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("jsonstore: sessionID cannot be empty")
	}
	return nil
}

func validateCheckpointInfo(info workflow.CheckpointInfo) error {
	if info.SessionID == "" {
		return fmt.Errorf("jsonstore: checkpoint sessionID cannot be empty")
	}
	if info.CheckpointID == "" {
		return fmt.Errorf("jsonstore: checkpointID cannot be empty")
	}
	return nil
}

func validateCheckpointSession(sessionID string, info workflow.CheckpointInfo) error {
	if info.SessionID != sessionID {
		return fmt.Errorf("jsonstore: checkpoint sessionID %q does not match sessionID %q", info.SessionID, sessionID)
	}
	return nil
}

func validateCheckpointLookup(sessionID string, info workflow.CheckpointInfo) error {
	if err := validateSessionID(sessionID); err != nil {
		return err
	}
	if err := validateCheckpointInfo(info); err != nil {
		return err
	}
	return validateCheckpointSession(sessionID, info)
}

func validateParentSession(sessionID string, parent *workflow.CheckpointInfo) error {
	if parent != nil && *parent != (workflow.CheckpointInfo{}) && parent.SessionID != sessionID {
		return fmt.Errorf("jsonstore: parent sessionID %q does not match sessionID %q", parent.SessionID, sessionID)
	}
	return nil
}

func checkpointFileName(sessionID string, info workflow.CheckpointInfo) string {
	protoPath := sessionID + "_" + info.CheckpointID + ".json"
	// Escape the proto path so session and checkpoint IDs cannot introduce path
	// separators or root-relative names. Dots are escaped separately because
	// QueryEscape leaves them unchanged.
	escaped := url.QueryEscape(protoPath)
	escaped = strings.ReplaceAll(escaped, "+", "%20")
	return strings.ReplaceAll(escaped, ".", "%2E")
}

type indexEntry struct {
	CheckpointInfo workflow.CheckpointInfo  `json:"checkpointInfo"`
	FileName       string                   `json:"fileName"`
	Parent         *workflow.CheckpointInfo `json:"parent,omitempty"`
}

func (e indexEntry) info() workflow.CheckpointInfo {
	return e.CheckpointInfo
}

func (s *FileSystemJSONStore) loadIndex() error {
	if _, err := s.indexFile.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("jsonstore: load index: %w", err)
	}

	// The index is an append-only JSONL file with one synced append per entry.
	// A crash mid-append can leave a torn final record, and a record whose
	// terminating newline was lost would fuse with the next append. Both are
	// repaired here so the store stays usable; a malformed or invalid record is
	// still reported as corruption, which leaves the file untouched.
	//
	// Records are read one at a time rather than reading the whole file into a
	// buffer: the decoded index and its deduplication map already scale with
	// the file, and buffering it as well would double the memory a large store
	// needs just to reopen.
	reader := bufio.NewReader(s.indexFile)
	var offset int64
	for {
		line, readErr := reader.ReadBytes('\n')
		switch {
		case readErr == nil:
			if err := s.decodeIndexLine(line); err != nil {
				return err
			}
			offset += int64(len(line))
		case errors.Is(readErr, io.EOF) && len(line) > 0:
			// The final record has no terminating newline. A complete entry only
			// lost its terminator and is kept; a record that stops in the middle
			// of a JSON value was torn by a crash and is dropped so subsequent
			// appends remain parseable. A record that is complete JSON but fails
			// validation is corruption rather than a torn append, so the file is
			// left untouched and the error is reported instead.
			if len(bytes.TrimSpace(line)) == 0 {
				if terr := s.indexFile.Truncate(offset); terr != nil {
					return fmt.Errorf("jsonstore: repair torn index record: %w", terr)
				}
			} else if err := s.decodeIndexLine(line); err == nil {
				if _, werr := s.indexFile.WriteAt([]byte{'\n'}, offset+int64(len(line))); werr != nil {
					return fmt.Errorf("jsonstore: repair unterminated index record: %w", werr)
				}
			} else if isIncompleteIndexRecord(line) {
				if terr := s.indexFile.Truncate(offset); terr != nil {
					return fmt.Errorf("jsonstore: repair torn index record: %w", terr)
				}
			} else {
				return err
			}
			if err := s.indexFile.Sync(); err != nil {
				return fmt.Errorf("jsonstore: sync repaired index: %w", err)
			}
			if _, err := s.indexFile.Seek(0, io.SeekEnd); err != nil {
				return fmt.Errorf("jsonstore: seek index: %w", err)
			}
			return nil
		case errors.Is(readErr, io.EOF):
			// Clean end of file at a record boundary: nothing to repair.
			if _, err := s.indexFile.Seek(0, io.SeekEnd); err != nil {
				return fmt.Errorf("jsonstore: seek index: %w", err)
			}
			return nil
		default:
			return fmt.Errorf("jsonstore: load index: %w", readErr)
		}
	}
}

// isIncompleteIndexRecord reports whether line ends in the middle of a JSON
// value, which is what an append torn by a crash looks like. Complete JSON that
// merely fails validation is not a torn append and must never be dropped.
func isIncompleteIndexRecord(line []byte) bool {
	var entry indexEntry
	return errors.Is(json.NewDecoder(bytes.NewReader(line)).Decode(&entry), io.ErrUnexpectedEOF)
}

// decodeIndexLine decodes and records one JSONL index record. Blank lines are
// ignored; any other undecodable line is reported as index corruption.
func (s *FileSystemJSONStore) decodeIndexLine(line []byte) error {
	if len(bytes.TrimSpace(line)) == 0 {
		return nil
	}
	var entry indexEntry
	if err := json.Unmarshal(line, &entry); err != nil {
		return fmt.Errorf("jsonstore: could not load store at %q; index corrupted: %w", s.root.Name(), err)
	}
	return s.addIndexEntry(entry)
}

// addIndexEntry validates a decoded index entry and records it, ignoring
// duplicates. It is only called while loading the index under the store lock.
func (s *FileSystemJSONStore) addIndexEntry(entry indexEntry) error {
	info := entry.info()
	if err := validateCheckpointInfo(info); err != nil {
		return fmt.Errorf("jsonstore: could not load store at %q; index corrupted: %w", s.root.Name(), err)
	}
	if entry.FileName == "" {
		entry.FileName = checkpointFileName(info.SessionID, info)
	}
	if _, exists := s.checkpointIndex[info]; exists {
		return nil
	}
	s.index = append(s.index, entry)
	s.checkpointIndex[info] = struct{}{}
	return nil
}

func (s *FileSystemJSONStore) getUnusedCheckpointInfo(sessionID string) workflow.CheckpointInfo {
	for {
		info := workflow.NewCheckpointInfo(sessionID)
		if _, ok := s.checkpointIndex[info]; !ok {
			return info
		}
	}
}

func (s *FileSystemJSONStore) appendIndexEntry(entry indexEntry) error {
	offset, err := s.indexFile.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if _, err := s.indexFile.Write(data); err != nil {
		_ = s.indexFile.Truncate(offset)
		_, _ = s.indexFile.Seek(offset, io.SeekStart)
		return err
	}
	if err := s.indexFile.Sync(); err != nil {
		_ = s.indexFile.Truncate(offset)
		_, _ = s.indexFile.Seek(offset, io.SeekStart)
		return err
	}
	return nil
}

// CreateCheckpoint implements [Store].
func (s *FileSystemJSONStore) CreateCheckpoint(_ context.Context, sessionID string, data json.RawMessage, parent *workflow.CheckpointInfo) (workflow.CheckpointInfo, error) {
	if err := validateSessionID(sessionID); err != nil {
		return workflow.CheckpointInfo{}, err
	}
	if err := validateParentSession(sessionID, parent); err != nil {
		return workflow.CheckpointInfo{}, err
	}
	if !json.Valid(data) {
		return workflow.CheckpointInfo{}, fmt.Errorf("jsonstore: checkpoint data is not valid JSON")
	}

	if err := s.checkOpen(); err != nil {
		return workflow.CheckpointInfo{}, err
	}

	info := s.getUnusedCheckpointInfo(sessionID)
	checkpointName := checkpointFileName(sessionID, info)

	if err := s.root.WriteFile(checkpointName, data, 0o644); err != nil {
		return workflow.CheckpointInfo{}, fmt.Errorf("jsonstore: write checkpoint: %w", err)
	}

	var parentCopy *workflow.CheckpointInfo
	if parent != nil {
		p := *parent
		parentCopy = &p
	}
	entry := indexEntry{CheckpointInfo: info, FileName: checkpointName, Parent: parentCopy}
	if err := s.appendIndexEntry(entry); err != nil {
		_ = s.root.Remove(checkpointName)
		return workflow.CheckpointInfo{}, fmt.Errorf("jsonstore: write index: %w", err)
	}
	s.index = append(s.index, entry)
	s.checkpointIndex[info] = struct{}{}

	return info, nil
}

// RetrieveCheckpoint implements [Store].
func (s *FileSystemJSONStore) RetrieveCheckpoint(_ context.Context, sessionID string, info workflow.CheckpointInfo) (json.RawMessage, error) {
	if err := validateCheckpointLookup(sessionID, info); err != nil {
		return nil, err
	}

	if err := s.checkOpen(); err != nil {
		return nil, err
	}

	if _, ok := s.checkpointIndex[info]; !ok {
		return nil, fmt.Errorf("jsonstore: checkpoint %s not found for session %s", info.CheckpointID, sessionID)
	}

	data, err := s.root.ReadFile(checkpointFileName(sessionID, info))
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("jsonstore: checkpoint %s not found for session %s", info.CheckpointID, sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("jsonstore: read checkpoint: %w", err)
	}
	return data, nil
}

// RetrieveIndex implements [Store].
func (s *FileSystemJSONStore) RetrieveIndex(_ context.Context, sessionID string, withParent *workflow.CheckpointInfo) ([]workflow.CheckpointInfo, error) {
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}
	if err := validateParentSession(sessionID, withParent); err != nil {
		return nil, err
	}

	if err := s.checkOpen(); err != nil {
		return nil, err
	}

	var result []workflow.CheckpointInfo
	for _, entry := range s.index {
		info := entry.info()
		if info.SessionID != sessionID {
			continue
		}
		if withParent != nil {
			if entry.Parent == nil || *entry.Parent != *withParent {
				continue
			}
		}
		result = append(result, info)
	}
	return result, nil
}
