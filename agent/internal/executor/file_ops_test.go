package executor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func callHandler(t *testing.T, h Handler, params any) (json.RawMessage, error) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return h.Handle(context.Background(), raw)
}

func TestFileListSortsFiltersAndLimits(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "bdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"zeta.txt", "alpha.txt", "mid.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, "alpha.txt"), filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}

	data, err := callHandler(t, fileListHandler{}, fileListParams{Path: dir})
	if err != nil {
		t.Fatalf("file_list: %v", err)
	}
	var res fileListResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatal(err)
	}
	if res.Path != dir || res.Truncated || len(res.Entries) != 6 {
		t.Fatalf("result = %+v", res)
	}
	want := []string{"adir", "bdir", "alpha.txt", "link.txt", "mid.txt", "zeta.txt"}
	for i, name := range want {
		if res.Entries[i].Name != name {
			t.Fatalf("entry[%d] = %q, want %q (all=%+v)", i, res.Entries[i].Name, name, res.Entries)
		}
	}
	if res.Entries[0].Kind != "dir" || res.Entries[2].Kind != "file" || res.Entries[3].Kind != "link" {
		t.Fatalf("kinds = %+v", res.Entries)
	}
	if res.Entries[2].Size != 1 || res.Entries[2].Mode != "0644" || res.Entries[2].Mtime <= 0 {
		t.Fatalf("file metadata = %+v", res.Entries[2])
	}

	// Limit truncates and sets the flag.
	data, err = callHandler(t, fileListHandler{}, fileListParams{Path: dir, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 2 || !res.Truncated {
		t.Fatalf("limited result = %+v", res)
	}

	// Error mapping.
	_, err = callHandler(t, fileListHandler{}, fileListParams{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	_, err = callHandler(t, fileListHandler{}, fileListParams{Path: filepath.Join(dir, "alpha.txt")})
	var taskErr *Error
	if !errors.As(err, &taskErr) || taskErr.Code != "E_NOT_DIR" {
		t.Fatalf("not-dir error = %v", err)
	}
	_, err = callHandler(t, fileListHandler{}, fileListParams{Path: filepath.Join(dir, "missing")})
	if !errors.As(err, &taskErr) || taskErr.Code != "E_NOT_FOUND" {
		t.Fatalf("missing error = %v", err)
	}
	if _, err := callHandler(t, fileListHandler{}, fileListParams{Path: "relative"}); err == nil {
		t.Fatal("relative path accepted")
	}
	if _, err := callHandler(t, fileListHandler{}, fileListParams{Path: ""}); err == nil {
		t.Fatal("empty path accepted")
	}
}

func TestFileDelete(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := callHandler(t, fileDeleteHandler{}, fileDeleteParams{Path: file}); err != nil {
		t.Fatalf("delete file: %v", err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still exists: %v", err)
	}

	// Missing path -> E_NOT_FOUND.
	_, err := callHandler(t, fileDeleteHandler{}, fileDeleteParams{Path: file})
	var taskErr *Error
	if !errors.As(err, &taskErr) || taskErr.Code != "E_NOT_FOUND" {
		t.Fatalf("missing delete error = %v", err)
	}

	// Non-empty dir without recursive -> E_NOT_EMPTY; with recursive -> removed.
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "a", "b", "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = callHandler(t, fileDeleteHandler{}, fileDeleteParams{Path: tree})
	if !errors.As(err, &taskErr) || taskErr.Code != "E_NOT_EMPTY" {
		t.Fatalf("non-empty delete error = %v", err)
	}
	if _, err := callHandler(t, fileDeleteHandler{}, fileDeleteParams{Path: tree, Recursive: true}); err != nil {
		t.Fatalf("recursive delete: %v", err)
	}
	if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tree still exists: %v", err)
	}

	// Empty dir without recursive is allowed; root is refused.
	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := callHandler(t, fileDeleteHandler{}, fileDeleteParams{Path: empty}); err != nil {
		t.Fatalf("delete empty dir: %v", err)
	}
	if _, err := callHandler(t, fileDeleteHandler{}, fileDeleteParams{Path: "/", Recursive: true}); err == nil {
		t.Fatal("root delete accepted")
	}
	if _, err := callHandler(t, fileDeleteHandler{}, fileDeleteParams{Path: "relative"}); err == nil {
		t.Fatal("relative delete accepted")
	}
}
