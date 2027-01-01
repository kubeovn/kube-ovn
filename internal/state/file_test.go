package state

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestWriteReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claims")
	if err := Write(path, []byte("previous"), 0o640); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	var writers sync.WaitGroup
	for _, value := range []string{"first", "second update", "third"} {
		writers.Go(func() {
			if err := Write(path, []byte(value), 0o600); err != nil {
				t.Error(err)
			}
		})
	}
	writers.Wait()
	if b, err := io.ReadAll(old); err != nil || string(b) != "previous" {
		t.Fatalf("original snapshot: %q, %v", b, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	switch string(b) {
	case "first", "second update", "third":
	default:
		t.Fatalf("partial snapshot %q", b)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("replacement mode: %v, %v", st, err)
	}
	if err := Write(filepath.Join(path, "subfile"), nil, 0o600); err == nil {
		t.Fatal("accepted non-directory parent")
	}
	if err := Write(filepath.Join(dir, "missing", "file"), nil, 0o600); !os.IsNotExist(err) {
		t.Fatalf("missing parent: %v", err)
	}
}

func TestWriteFailedRename(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "plan")
	if err := os.Mkdir(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Write(dst, []byte("new"), 0o600); err == nil {
		t.Fatal("replaced a directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() || entries[0].Name() != "plan" {
		t.Fatalf("failed rename left %v: %v", entries, err)
	}
}

func TestCreateDoesNotReplace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "database")
	if err := Create(path, []byte("live"), PrivateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := Create(path, []byte("seed"), PrivateFileMode); !os.IsExist(err) {
		t.Fatalf("expected existing file: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "live" {
		t.Fatalf("existing data changed: %q %v", data, err)
	}
}
