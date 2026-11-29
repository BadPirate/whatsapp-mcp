package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAllowedMediaPathSpoolWorksWithoutMediaDir(t *testing.T) {
	spool := t.TempDir()
	outside := t.TempDir()
	oldMedia, oldSpool := mediaDir, spoolDir
	mediaDir, spoolDir = "", spool
	t.Cleanup(func() { mediaDir, spoolDir = oldMedia, oldSpool })

	inside := filepath.Join(spool, "f.jpg")
	other := filepath.Join(outside, "f.jpg")
	for _, p := range []string{inside, other} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := allowedMediaPath(inside); err != nil {
		t.Fatalf("spool file refused: %v", err)
	}
	if _, err := allowedMediaPath(other); err == nil {
		t.Fatal("file outside both folders accepted")
	}
	link := filepath.Join(spool, "link.jpg")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if _, err := allowedMediaPath(link); err == nil {
		t.Fatal("symlink out of the spool accepted")
	}

	mediaDir = outside
	if _, err := allowedMediaPath(other); err != nil {
		t.Fatalf("media dir file refused: %v", err)
	}
}
