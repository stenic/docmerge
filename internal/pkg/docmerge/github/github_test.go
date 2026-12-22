package github

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestExtract(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name, content string, typ byte) {
		t.Helper()
		hdr := &tar.Header{Name: name, Mode: 0644, Typeflag: typ}
		if typ == tar.TypeSymlink {
			hdr.Linkname = content
			content = ""
		}
		hdr.Size = int64(len(content))
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	add("o-r-abc/main.go", "package main", tar.TypeReg)
	add("o-r-abc/docs/a.md", "hello", tar.TypeReg)
	add("o-r-abc/docs/sub/empty.md", "", tar.TypeReg)
	add("o-r-abc/docs/link.md", "a.md", tar.TypeSymlink)
	add("o-r-abc/docs/img.png", "version https://git-lfs.github.com/spec/v1\noid sha256:00\nsize 1\n", tar.TypeReg)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	files := map[string]string{
		"docs/a.md":         filepath.Join(dir, "a.md"),
		"docs/sub/empty.md": filepath.Join(dir, "empty.md"),
		"docs/link.md":      filepath.Join(dir, "link.md"),
		"docs/img.png":      filepath.Join(dir, "img.png"),
		"docs/ignored.md":   filepath.Join(dir, "ignored.md"),
	}
	done, err := extract(&buf, files)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]bool{"docs/a.md": true, "docs/sub/empty.md": true}
	if !reflect.DeepEqual(done, want) {
		t.Errorf("done = %v, want %v", done, want)
	}
	if b, err := os.ReadFile(files["docs/a.md"]); err != nil || string(b) != "hello" {
		t.Errorf("a.md = %q, %v", b, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) {
		t.Errorf("wrote %d files, want %d", len(entries), len(want))
	}
}
