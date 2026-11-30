package ocihelper

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractTarToDirMasksFileTypeBits(t *testing.T) {
	const contents = "kind: CustomResourceDefinition\n"
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	if err := w.WriteHeader(&tar.Header{
		Name:     "crd.yaml",
		Mode:     0o100644,
		Size:     int64(len(contents)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := w.Write([]byte(contents)); err != nil {
		t.Fatalf("write tar contents: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}

	destDir := t.TempDir()
	if err := extractTarToDir(bytes.NewReader(archive.Bytes()), destDir); err != nil {
		t.Fatalf("extract tar: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(destDir, "crd.yaml"))
	if err != nil {
		t.Fatalf("read extracted file: %v", err)
	}
	if string(got) != contents {
		t.Fatalf("extracted contents = %q, want %q", got, contents)
	}
}
