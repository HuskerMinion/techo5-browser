package runtime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

type ent struct {
	h    tar.Header
	body string
}

func build(t *testing.T, ents []ent) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range ents {
		h := e.h
		h.Size = int64(len(e.body))
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(e.body))
	}
	tw.Close()
	gz.Close()
	return &buf
}

func TestExtractSafe(t *testing.T) {
	root := filepath.Join(t.TempDir(), "rt")
	outside := t.TempDir()
	buf := build(t, []ent{
		{h: tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}},
		{h: tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755}},
		{h: tar.Header{Name: "bin/ok", Typeflag: tar.TypeReg, Mode: 0o755}, body: "ok"},
		{h: tar.Header{Name: "bin/sh", Typeflag: tar.TypeSymlink, Linkname: "ok"}},
		{h: tar.Header{Name: "bin/abs", Typeflag: tar.TypeSymlink, Linkname: "/bin/ok"}},
		{h: tar.Header{Name: "bin/hard", Typeflag: tar.TypeLink, Linkname: "bin/ok"}},
		{h: tar.Header{Name: "bin/evil", Typeflag: tar.TypeSymlink, Linkname: "../../../etc/passwd"}},
		{h: tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
		{h: tar.Header{Name: "/abs", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
		{h: tar.Header{Name: "a/../../escape2", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
		{h: tar.Header{Name: "dev/null", Typeflag: tar.TypeChar, Mode: 0o666}},
		{h: tar.Header{Name: "dev/fifo", Typeflag: tar.TypeFifo, Mode: 0o666}},
		{h: tar.Header{Name: "bin/evilhard", Typeflag: tar.TypeLink, Linkname: "../../x"}},
		{h: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: outside}},
	})
	// "link" points at an absolute path, which is read inside the root, so it is kept but harmless; the
	// next entry must still not write through anything outside.
	if err := ExtractTarGz(buf, root); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"bin/ok", "bin/sh", "bin/abs", "bin/hard"} {
		if _, err := os.Lstat(filepath.Join(root, p)); err != nil {
			t.Errorf("%s missing: %v", p, err)
		}
	}
	for _, p := range []string{"bin/evil", "dev/null", "dev/fifo", "bin/evilhard"} {
		if _, err := os.Lstat(filepath.Join(root, p)); err == nil {
			t.Errorf("%s should have been skipped", p)
		}
	}
	for _, p := range []string{filepath.Join(root, "..", "escape"), filepath.Join(root, "..", "escape2"), "/abs"} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s escaped", p)
		}
	}
}

func TestExtractRefusesWriteThroughSymlink(t *testing.T) {
	root := filepath.Join(t.TempDir(), "rt")
	buf := build(t, []ent{
		{h: tar.Header{Name: "d", Typeflag: tar.TypeSymlink, Linkname: "sub"}},
		{h: tar.Header{Name: "d/file", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
	})
	if err := ExtractTarGz(buf, root); err == nil {
		t.Fatal("want an error writing through a symlink")
	}
}

// A hard link whose source goes through a symlinked folder (one pointing outside) is skipped: it
// would link a file from outside the root into it.
func TestExtractHardLinkNotThroughSymlink(t *testing.T) {
	root := filepath.Join(t.TempDir(), "rt")
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf := build(t, []ent{
		{h: tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: outside}},
		{h: tar.Header{Name: "stolen", Typeflag: tar.TypeLink, Linkname: "a/secret"}},
	})
	if err := ExtractTarGz(buf, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "stolen")); err == nil {
		t.Error("a file from outside was linked in")
	}
}

func TestLinkInside(t *testing.T) {
	for _, c := range []struct {
		name, target string
		want         bool
	}{
		{"bin/sh", "busybox", true},
		{"usr/bin/x", "../../bin/busybox", true},
		{"bin/x", "/bin/busybox", true},
		{"bin/x", "../../etc", false},
		{"bin/x", "/../etc", false},
		{"bin/x", "", false},
	} {
		if got := linkInside(c.name, c.target); got != c.want {
			t.Errorf("%s -> %s: got %v", c.name, c.target, got)
		}
	}
}
