// Copyright (c) Microsoft. All rights reserved.

package checkpoint_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/microsoft/agent-framework-go/workflow"
	"github.com/microsoft/agent-framework-go/workflow/checkpoint"
)

func newFileSystemJSONStore(t *testing.T, dir string) *checkpoint.FileSystemJSONStore {
	t.Helper()
	store, err := checkpoint.NewFileSystemJSONStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return store
}

func checkpointFileName(sessionID string, info workflow.CheckpointInfo) string {
	protoPath := sessionID + "_" + info.CheckpointID + ".json"
	escaped := url.QueryEscape(protoPath)
	escaped = strings.ReplaceAll(escaped, "+", "%20")
	return strings.ReplaceAll(escaped, ".", "%2E")
}

func readIndexLines(t *testing.T, dir string) []struct {
	CheckpointInfo workflow.CheckpointInfo  `json:"checkpointInfo"`
	FileName       string                   `json:"fileName"`
	Parent         *workflow.CheckpointInfo `json:"parent,omitempty"`
} {
	t.Helper()

	file, err := os.Open(filepath.Join(dir, "index.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()

	var entries []struct {
		CheckpointInfo workflow.CheckpointInfo  `json:"checkpointInfo"`
		FileName       string                   `json:"fileName"`
		Parent         *workflow.CheckpointInfo `json:"parent,omitempty"`
	}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var entry struct {
			CheckpointInfo workflow.CheckpointInfo  `json:"checkpointInfo"`
			FileName       string                   `json:"fileName"`
			Parent         *workflow.CheckpointInfo `json:"parent,omitempty"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return entries
}

func pathIsUnder(root, candidate string) bool {
	root = filepath.Clean(root)
	candidate = filepath.Clean(candidate)
	for {
		if candidate == root {
			return true
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return false
		}
		candidate = parent
	}
}

func TestJSONManager_FileStoreLatestIsLastCommitted(t *testing.T) {
	store := newFileSystemJSONStore(t, t.TempDir())
	manager := checkpoint.NewJSONManager(store)
	const sessionID = "session-latest"
	var committed []workflow.CheckpointInfo
	var parent *workflow.CheckpointInfo
	for i := 0; i < 8; i++ {
		value, err := json.Marshal(fmt.Sprintf("checkpoint-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		info, err := store.CreateCheckpoint(t.Context(), sessionID, value, parent)
		if err != nil {
			t.Fatal(err)
		}
		committed = append(committed, info)
		parent = new(info)
	}
	index, err := store.RetrieveIndex(t.Context(), sessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	latest, err := manager.LatestCheckpoint(t.Context(), sessionID)
	if err != nil || latest == nil || *latest != committed[len(committed)-1] || !slices.Equal(index, committed) {
		t.Fatalf("index/latest = %v/%v, %v, want committed order and final checkpoint", index, latest, err)
	}
}

func TestFileSystemJSONStore_RetrieveIndexIsSessionScoped(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)
	first, err := store.CreateCheckpoint(t.Context(), "first-session", json.RawMessage(`{"test":"data"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateCheckpoint(t.Context(), "second-session", json.RawMessage(`{"test":"data"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	index, err := store.RetrieveIndex(t.Context(), "first-session", nil)
	if err != nil || !slices.Equal(index, []workflow.CheckpointInfo{first}) || slices.Contains(index, second) {
		t.Fatalf("first session index = %v, %v", index, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := newFileSystemJSONStore(t, dir)
	index, err = reopened.RetrieveIndex(t.Context(), "second-session", nil)
	if err != nil || !slices.Equal(index, []workflow.CheckpointInfo{second}) || slices.Contains(index, first) {
		t.Fatalf("second session index = %v, %v", index, err)
	}
}

func TestFileSystemJSONStore_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	ctx := context.Background()
	sessionID := "session-1"
	data := json.RawMessage(`{"stepNumber":42,"workflowInfo":{}}`)

	info, err := store.CreateCheckpoint(ctx, sessionID, data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.SessionID != sessionID {
		t.Errorf("expected session %q, got %q", sessionID, info.SessionID)
	}

	got, err := store.RetrieveCheckpoint(ctx, sessionID, info)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(data) {
		t.Errorf("data mismatch:\n  want: %s\n  got:  %s", data, got)
	}
}

func TestFileSystemJSONStore_RetrieveCheckpointReturnsPersistedData(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	ctx := context.Background()
	sessionID := "session-retrieve"
	data := json.RawMessage(`{"name":"test","value":42}`)

	info, err := store.CreateCheckpoint(ctx, sessionID, data, nil)
	if err != nil {
		t.Fatal(err)
	}
	retrieved, err := store.RetrieveCheckpoint(ctx, sessionID, info)
	if err != nil {
		t.Fatal(err)
	}

	var got struct {
		Name  string `json:"name"`
		Value int    `json:"value"`
	}
	if err := json.Unmarshal(retrieved, &got); err != nil {
		t.Fatal(err)
	}
	if got.Name != "test" {
		t.Fatalf("name = %q, want %q", got.Name, "test")
	}
	if got.Value != 42 {
		t.Fatalf("value = %d, want %d", got.Value, 42)
	}
}

func TestFileSystemJSONStore_PersistsIndexImmediately(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	ctx := context.Background()
	sessionID := "session-index-flush"
	info, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":0}`), nil)
	if err != nil {
		t.Fatal(err)
	}

	indexPath := filepath.Join(dir, "index.jsonl")
	indexStat, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if indexStat.Size() == 0 {
		t.Fatal("expected index.jsonl to be flushed before close")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	index := readIndexLines(t, dir)
	if len(index) != 1 {
		t.Fatalf("expected 1 index entry, got %d", len(index))
	}
	if index[0].CheckpointInfo != info {
		t.Fatalf("index entry = %+v, want %+v", index[0].CheckpointInfo, info)
	}
	if index[0].FileName != checkpointFileName(sessionID, info) {
		t.Fatalf("index file name = %q, want %q", index[0].FileName, checkpointFileName(sessionID, info))
	}
}

func TestFileSystemJSONStore_Index(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	ctx := context.Background()
	sessionID := "session-1"
	info1, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":0}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	info2, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":0}`), &info1)
	if err != nil {
		t.Fatal(err)
	}
	info3, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":0}`), nil)
	if err != nil {
		t.Fatal(err)
	}

	index, err := store.RetrieveIndex(ctx, sessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(index) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(index))
	}
	if index[0].CheckpointID != info1.CheckpointID {
		t.Errorf("index[0] = %q, want %q", index[0].CheckpointID, info1.CheckpointID)
	}
	if index[1].CheckpointID != info2.CheckpointID {
		t.Errorf("index[1] = %q, want %q", index[1].CheckpointID, info2.CheckpointID)
	}
	if want := []workflow.CheckpointInfo{info1, info2, info3}; !slices.Equal(index, want) {
		t.Errorf("index = %+v, want %+v", index, want)
	}
	if index[0] == index[1] || index[0] == index[2] || index[1] == index[2] {
		t.Errorf("index contains duplicate checkpoints: %+v", index)
	}
}

func TestFileSystemJSONStore_PersistsToDisk(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	ctx := context.Background()
	sessionID := "session-persist"
	data := json.RawMessage(`{"hello":"world"}`)
	info, err := store.CreateCheckpoint(ctx, sessionID, data, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Create a new store instance over the same directory.
	store2 := newFileSystemJSONStore(t, dir)

	got, err := store2.RetrieveCheckpoint(ctx, sessionID, info)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(data) {
		t.Errorf("data mismatch after reload:\n  want: %s\n  got:  %s", data, got)
	}

	index, err := store2.RetrieveIndex(ctx, sessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(index) != 1 {
		t.Fatalf("expected 1 entry after reload, got %d", len(index))
	}
}

func TestFileSystemJSONStore_RetrieveIndexDeduplicatesPersistedEntries(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)
	info, err := store.CreateCheckpoint(t.Context(), "session", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	indexPath := filepath.Join(dir, "index.jsonl")
	data, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(indexPath, append(data, data...), 0o644); err != nil {
		t.Fatal(err)
	}

	reopened := newFileSystemJSONStore(t, dir)
	index, err := reopened.RetrieveIndex(t.Context(), "session", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []workflow.CheckpointInfo{info}; !slices.Equal(index, want) {
		t.Fatalf("RetrieveIndex() = %v, want %v", index, want)
	}
}

func TestFileSystemJSONStore_NotFound(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	_, err := store.RetrieveCheckpoint(context.Background(), "session-1", workflow.CheckpointInfo{
		SessionID:    "session-1",
		CheckpointID: "nonexistent",
	})
	if err == nil {
		t.Fatal("expected error for nonexistent checkpoint")
	}
}

func TestFileSystemJSONStore_EmptySessionID(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	_, err := store.CreateCheckpoint(context.Background(), "", json.RawMessage(`{}`), nil)
	if err == nil {
		t.Fatal("expected error for empty session ID")
	}
}

func TestFileSystemJSONStore_NonExistentDir(t *testing.T) {
	dir := t.TempDir()
	subdir := dir + "/nested/deep"
	store := newFileSystemJSONStore(t, subdir)

	_, err := store.CreateCheckpoint(context.Background(), "s1", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(subdir); os.IsNotExist(err) {
		t.Fatal("expected directory to be created")
	}
}

func TestFileSystemJSONStore_ParentTracking(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	ctx := context.Background()
	sessionID := "session-parent"
	info1, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":0}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	info2, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":1}`), &info1)
	if err != nil {
		t.Fatal(err)
	}
	info3, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":2}`), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Filter by parent
	children, err := store.RetrieveIndex(ctx, sessionID, &info1)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 1 {
		t.Fatalf("expected 1 child, got %d", len(children))
	}
	if children[0].CheckpointID != info2.CheckpointID {
		t.Errorf("expected child %q, got %q", info2.CheckpointID, children[0].CheckpointID)
	}
	for _, root := range []workflow.CheckpointInfo{info1, info3} {
		if slices.Contains(children, root) {
			t.Errorf("children contains root checkpoint %+v", root)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := newFileSystemJSONStore(t, dir)
	children, err = reopened.RetrieveIndex(ctx, sessionID, &info1)
	if err != nil || !slices.Equal(children, []workflow.CheckpointInfo{info2}) {
		t.Fatalf("reopened child index = %v, %v, want [%v]", children, err, info2)
	}
}

func TestFileSystemJSONStore_CreateCheckpointRejectsMismatchedParentSession(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	parent := workflow.CheckpointInfo{SessionID: "other-session", CheckpointID: "parent"}
	_, err := store.CreateCheckpoint(context.Background(), "session", json.RawMessage(`{}`), &parent)
	if err == nil {
		t.Fatal("expected mismatched parent session error")
	}
}

func TestFileSystemJSONStore_RetrieveCheckpointRejectsMismatchedSession(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	info, err := store.CreateCheckpoint(context.Background(), "session", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.RetrieveCheckpoint(context.Background(), "other-session", info)
	if err == nil {
		t.Fatal("expected mismatched checkpoint session error")
	}
}

func TestFileSystemJSONStore_RetrieveIndexRejectsMismatchedParentSession(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	parent := workflow.CheckpointInfo{SessionID: "other-session", CheckpointID: "parent"}
	_, err := store.RetrieveIndex(context.Background(), "session", &parent)
	if err == nil {
		t.Fatal("expected mismatched parent session error")
	}
}

func TestFileSystemJSONStore_RetrieveIndexAllowsZeroParentFilter(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	var parent workflow.CheckpointInfo
	index, err := store.RetrieveIndex(context.Background(), "session", &parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(index) != 0 {
		t.Fatalf("index length = %d, want 0", len(index))
	}
}

func runEscapeRootFolderTest(t *testing.T, escapingPath string) {
	t.Helper()

	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	naivePath := filepath.Join(dir, escapingPath)
	if pathIsUnder(dir, naivePath) {
		t.Fatalf("test setup invalid: naive path %q should be outside root %q", naivePath, dir)
	}

	info, err := store.CreateCheckpoint(context.Background(), escapingPath, json.RawMessage(`{"test":"data"}`), nil)
	if err != nil {
		t.Fatal(err)
	}

	naivePathWithCheckpointID := filepath.Join(dir, escapingPath+"_"+info.CheckpointID+".json")
	if _, err := os.Stat(naivePathWithCheckpointID); err == nil {
		t.Fatalf("naive path exists: %s", naivePathWithCheckpointID)
	}

	actualPath := filepath.Join(dir, checkpointFileName(escapingPath, info))
	if !pathIsUnder(dir, actualPath) {
		t.Fatalf("actual path %q should be under root %q", actualPath, dir)
	}
	if _, err := os.Stat(actualPath); err != nil {
		t.Fatalf("expected escaped checkpoint file: %v", err)
	}
}

func TestFileSystemJSONStore_CreateCheckpointShouldNotEscapeRootFolder(t *testing.T) {
	runEscapeRootFolderTest(t, "../valid_suffix")
	if runtime.GOOS == "windows" {
		runEscapeRootFolderTest(t, "..\\valid_suffix")
	}
}

func TestFileSystemJSONStore_CreateCheckpointEscapesInvalidChars(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	const invalidPathCharsWin32 = `\/:*?"<>|`
	const invalidPathCharsUnix = `/`
	const invalidPathCharsMacOS = `/:`

	for _, invalidChars := range []string{invalidPathCharsWin32, invalidPathCharsUnix, invalidPathCharsMacOS} {
		runID := "prefix_" + invalidChars + "_suffix"
		info, err := store.CreateCheckpoint(context.Background(), runID, json.RawMessage(`{"test":"data"}`), nil)
		if err != nil {
			t.Errorf("CreateCheckpoint(%q): %v", runID, err)
		}
		actualPath := filepath.Join(dir, checkpointFileName(runID, info))
		if _, err := os.Stat(actualPath); err != nil {
			t.Errorf("expected escaped checkpoint file for session ID %q: %v", runID, err)
		}
	}
}

func TestFileSystemJSONStore_SameDirectoryAlreadyInUse(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)

	if _, err := checkpoint.NewFileSystemJSONStore(dir); err == nil {
		t.Fatal("expected error for store directory already in use")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := checkpoint.NewFileSystemJSONStore(dir)
	if err != nil {
		t.Fatalf("expected store to reopen after close: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

func appendToIndexFile(t *testing.T, dir, content string) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(dir, "index.jsonl"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

func rewriteIndexFile(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "index.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readIndexFile(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "index.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFileSystemJSONStore_RecoversTornFinalRecord(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)
	ctx := context.Background()
	const sessionID = "session-torn"
	first, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":1}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate a crash mid-append: a partial record with no terminating newline.
	appendToIndexFile(t, dir, `{"checkpointInfo":{"sessionId":"`+sessionID)

	reopened := newFileSystemJSONStore(t, dir)
	got, err := reopened.RetrieveCheckpoint(ctx, sessionID, first)
	if err != nil {
		t.Fatalf("retrieve checkpoint after torn record: %v", err)
	}
	if string(got) != `{"step":1}` {
		t.Errorf("data mismatch: %s", got)
	}
	// The repaired index must accept further commits and keep records separate.
	second, err := reopened.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":2}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	final := newFileSystemJSONStore(t, dir)
	index, err := final.RetrieveIndex(ctx, sessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(index, []workflow.CheckpointInfo{first, second}) {
		t.Fatalf("index after repair = %v, want both checkpoints", index)
	}
	if _, err := final.RetrieveCheckpoint(ctx, sessionID, second); err != nil {
		t.Fatalf("retrieve second checkpoint: %v", err)
	}
}

func TestFileSystemJSONStore_RepairsMissingTrailingNewline(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)
	ctx := context.Background()
	const sessionID = "session-newline"
	first, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":1}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":2}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Strip the final newline, as if the last append lost its terminator.
	indexData := readIndexFile(t, dir)
	if !strings.HasSuffix(indexData, "\n") {
		t.Fatalf("index file should end with a newline")
	}
	rewriteIndexFile(t, dir, strings.TrimSuffix(indexData, "\n"))

	reopened := newFileSystemJSONStore(t, dir)
	index, err := reopened.RetrieveIndex(ctx, sessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(index, []workflow.CheckpointInfo{first, second}) {
		t.Fatalf("index = %v, want both checkpoints", index)
	}
	third, err := reopened.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":3}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	// Every record must still parse: the repaired file ends with a newline,
	// so the next append cannot fuse two records into one line.
	entries := readIndexLines(t, dir)
	if len(entries) != 3 {
		t.Fatalf("index entries = %d, want 3", len(entries))
	}
	if !strings.HasSuffix(readIndexFile(t, dir), "\n") {
		t.Errorf("repaired index file should end with a newline")
	}
	final := newFileSystemJSONStore(t, dir)
	got, err := final.RetrieveCheckpoint(ctx, sessionID, third)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"step":3}` {
		t.Errorf("data mismatch: %s", got)
	}
}

func TestFileSystemJSONStore_RejectsInvalidUnterminatedFinalRecord(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)
	ctx := context.Background()
	const sessionID = "session-invalid-tail"
	if _, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":1}`), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// A complete record, only missing its newline, whose metadata is invalid: an
	// empty checkpoint ID. It is not a torn append, so it must not be truncated.
	appendToIndexFile(t, dir, `{"checkpointInfo":{"sessionId":"`+sessionID+`","checkpointId":""},"fileName":"invalid.json"}`)
	before := readIndexFile(t, dir)

	if _, err := checkpoint.NewFileSystemJSONStore(dir); err == nil {
		t.Fatal("expected an error for a complete but invalid final index record")
	}
	if after := readIndexFile(t, dir); after != before {
		t.Fatalf("index file was modified: before %q, after %q", before, after)
	}
}

func TestFileSystemJSONStore_SkipsBlankIndexLines(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)
	ctx := context.Background()
	const sessionID = "session-blank"
	first, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":1}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":2}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Rewrite the index inserting blank lines between and after records.
	lines := strings.Split(strings.TrimSuffix(readIndexFile(t, dir), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("index lines = %d, want 2", len(lines))
	}
	rewriteIndexFile(t, dir, lines[0]+"\n\n"+lines[1]+"\n\n")

	reopened := newFileSystemJSONStore(t, dir)
	index, err := reopened.RetrieveIndex(ctx, sessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(index, []workflow.CheckpointInfo{first, second}) {
		t.Fatalf("index = %v, want both checkpoints", index)
	}
}

func TestFileSystemJSONStore_RejectsCorruptedMiddleRecord(t *testing.T) {
	dir := t.TempDir()
	store := newFileSystemJSONStore(t, dir)
	ctx := context.Background()
	const sessionID = "session-corrupt"
	if _, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":1}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateCheckpoint(ctx, sessionID, json.RawMessage(`{"step":2}`), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// A malformed record in the middle of the file is real corruption.
	lines := strings.Split(strings.TrimSuffix(readIndexFile(t, dir), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("index lines = %d, want 2", len(lines))
	}
	rewriteIndexFile(t, dir, lines[0]+"\nnot-json\n"+lines[1]+"\n")

	_, err := checkpoint.NewFileSystemJSONStore(dir)
	if err == nil {
		t.Fatalf("expected an error for a corrupted middle record, got nil")
	}
	if !strings.Contains(err.Error(), "index corrupted") {
		t.Fatalf("error = %v, want an index corrupted error", err)
	}
}

// TestFileSystemJSONStore_LoadsLargeIndex ensures a store whose index exceeds
// the 1 MiB buffer the previous loader's scanner was limited to still opens.
func TestFileSystemJSONStore_LoadsLargeIndex(t *testing.T) {
	const sessionID = "session-large"
	const entries = 20000

	dir := t.TempDir()
	var index strings.Builder
	for i := 0; i < entries; i++ {
		fmt.Fprintf(&index, `{"checkpointInfo":{"sessionId":%q,"checkpointId":"cp-%06d"}}`+"\n", sessionID, i)
	}
	if index.Len() <= 1<<20 {
		t.Fatalf("index is only %d bytes; it must exceed the old 1 MiB buffer", index.Len())
	}
	if err := os.WriteFile(filepath.Join(dir, "index.jsonl"), []byte(index.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	store := newFileSystemJSONStore(t, dir)
	got, err := store.RetrieveIndex(context.Background(), sessionID, nil)
	if err != nil {
		t.Fatalf("retrieve index: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if len(got) != entries {
		t.Fatalf("index entries = %d, want %d", len(got), entries)
	}
	if got[0].CheckpointID != "cp-000000" || got[entries-1].CheckpointID != "cp-019999" {
		t.Fatalf("index order changed: first %q, last %q", got[0].CheckpointID, got[entries-1].CheckpointID)
	}
}
