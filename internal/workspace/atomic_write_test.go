package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWriteRootAtomicReplacesBytesAndCleansTemp(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := WriteRootAtomic(root, filepath.Join("files", "notes.txt"), []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteRootAtomic(root, filepath.Join("files", "notes.txt"), []byte("new\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := root.Mkdir(filepath.Join("files", "directory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteRootAtomic(root, filepath.Join("files", "directory"), []byte("not a directory"), 0o644); err == nil {
		t.Fatal("file replacement over a directory succeeded")
	}
	entries, err := os.ReadDir(filepath.Join(dir, "files"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, []string{"directory", "notes.txt"}) {
		t.Fatalf("unexpected file entries: %v", names)
	}
	if got, err := root.ReadFile(filepath.Join("files", "notes.txt")); err != nil || string(got) != "new\r\n" {
		t.Fatalf("replacement = %q (%v)", got, err)
	}
}
