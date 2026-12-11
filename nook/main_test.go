package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCreateStarterFoldersIsIdempotent(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 2; i++ {
		if err := createStarterFolders(root); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"Documents", "Data", "Media"} {
		info, err := os.Stat(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() {
			t.Errorf("%s is not a directory", name)
		}
	}
}

func TestCreateStarterFoldersRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(root, "Documents")); err != nil {
		t.Fatal(err)
	}
	if err := createStarterFolders(root); err == nil {
		t.Fatal("symlinked starter folder was accepted")
	}
}
