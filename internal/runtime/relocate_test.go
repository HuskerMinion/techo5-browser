package runtime

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRerootRPath(t *testing.T) {
	got, ch := RerootRPath("/d/rt", "/usr/lib/pulseaudio:$ORIGIN:/d/rt/usr/lib:/lib")
	if !ch || got != "/d/rt/usr/lib/pulseaudio:$ORIGIN:/d/rt/usr/lib:/d/rt/lib" {
		t.Fatalf("got %q %v", got, ch)
	}
	if got, ch := RerootRPath("/d/rt", "$ORIGIN/../lib"); ch || got != "$ORIGIN/../lib" {
		t.Fatalf("got %q %v", got, ch)
	}
	if _, ch := RerootRPath("/d/rt", ""); ch {
		t.Fatal("empty changed")
	}
}

func TestRelocateFinds(t *testing.T) {
	root := t.TempDir()
	put := func(rel string, data []byte, mode os.FileMode) {
		p := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, data, mode); err != nil {
			t.Fatal(err)
		}
	}
	prog := craft(2, binary.LittleEndian, etDyn, ptInterp)
	put("usr/bin/chromium-helper", prog, 0o755)
	put("usr/bin/patchelf", prog, 0o755)
	put("usr/bin/script", []byte("#!/bin/sh\n"), 0o755)
	put("usr/bin/notexec", prog, 0o644)
	put("usr/lib/chromium/chromium", prog, 0o755)
	put("usr/lib/libx.so", prog, 0o755)          // a library: not run, left alone
	put("lib/ld-musl-aarch64.so.1", prog, 0o755) // the loader: never patched
	put("usr/lib/chromium/libEGL.so.1", prog, 0o755)
	put("usr/libexec/Xorg.wrap", prog, 0o555) // read-only: made writable for patchelf
	put("usr/libexec/Xorg", prog, 0o755)      // Xorg lives here, the reason for searching everywhere
	put("bin/static", craft(2, binary.LittleEndian, etExec, 1), 0o755)

	var cmds [][]string
	n, err := Relocate(context.Background(), root, func(_ context.Context, argv, _ []string) error {
		cmds = append(cmds, argv)
		return nil
	})
	if err != nil || n != 4 || len(cmds) != 4 {
		t.Fatalf("n=%d cmds=%d err=%v", n, len(cmds), err)
	}
	if fi, err := os.Stat(filepath.Join(root, "usr/libexec/Xorg.wrap")); err != nil || fi.Mode().Perm()&0o200 == 0 {
		t.Fatalf("Xorg.wrap left read-only: %v %v", fi.Mode(), err)
	}
	want := PatchelfCommand(root, filepath.Join(root, "usr/bin/chromium-helper"), LibPath(root))
	if !slices.ContainsFunc(cmds, func(c []string) bool { return slices.Equal(c, want) }) {
		t.Fatalf("missing %v in %v", want, cmds)
	}
	if want[0] != filepath.Join(root, "lib/ld-musl-aarch64.so.1") || !slices.Contains(want, "--set-interpreter") || want[len(want)-3] != "--set-rpath" {
		t.Fatalf("bad command %v", want)
	}
}

// Every program gets the runtime's library folders as its rpath, after its own entries re-rooted, so
// nothing it opens later falls through to the device's own libraries.
func TestRunPath(t *testing.T) {
	root := "/d/rt"
	if got := runPath(root, ""); got != LibPath(root) {
		t.Errorf("no rpath: got %q", got)
	}
	if got, want := runPath(root, "$ORIGIN:/usr/lib/chromium"), "$ORIGIN:/d/rt/usr/lib/chromium:"+LibPath(root); got != want {
		t.Errorf("own rpath: got %q, want %q", got, want)
	}
	if got := runPath(root, "/d/rt/usr/lib"); got != "/d/rt/usr/lib" {
		t.Errorf("already there: got %q", got)
	}
}
