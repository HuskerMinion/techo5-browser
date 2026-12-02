package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

// A fake install: what links what is given by the test, not read from real ELF files.
func trimRoot(t *testing.T, links map[string][]string) string {
	t.Helper()
	root := t.TempDir()
	elfFile := func(rel string) {
		p := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("\x7fELF fake"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		"usr/lib/chromium/chromium", "usr/bin/cage", "usr/bin/gtk4-launch", "usr/bin/patchelf",
		"usr/lib/libnss3.so", "usr/lib/libsoftokn3.so.133", "usr/lib/libgtk-4.so.1.22", "usr/lib/libflite.so.2.2",
		"usr/lib/libavcodec.so.62.1", "usr/lib/libx265.so.215", "usr/lib/libwlroots-0.20.so",
		"usr/lib/gstreamer-1.0/libgstnvcodec.so", "lib/ld-musl-aarch64.so.1", "lib/libunused.so.1",
	} {
		elfFile(rel)
	}
	ln := func(target, rel string) {
		if err := os.Symlink(target, filepath.Join(root, rel)); err != nil {
			t.Fatal(err)
		}
	}
	ln("libavcodec.so.62.1", "usr/lib/libavcodec.so.62")
	ln("/usr/lib/libgtk-4.so.1.22", "usr/lib/libgtk-4.so.1") // absolute: a runtime path
	ln("libflite.so.2.2", "usr/lib/libflite.so.2")
	os.MkdirAll(filepath.Join(root, "usr/share/icu/76"), 0o755)
	os.WriteFile(filepath.Join(root, "usr/share/icu/76/data.dat"), make([]byte, 1000), 0o644)
	os.MkdirAll(filepath.Join(root, "usr/share/fonts/dejavu"), 0o755)
	for _, f := range []string{"DejaVuSans.ttf", "DejaVuSans-Bold.ttf", "DejaVuSerif.ttf", "DejaVuSansCondensed.ttf", "DejaVuSansMono.ttf"} {
		os.WriteFile(filepath.Join(root, "usr/share/fonts/dejavu", f), []byte("font"), 0o644)
	}
	old := neededOf
	t.Cleanup(func() { neededOf = old })
	neededOf = func(p string) ([]string, error) {
		rel, _ := filepath.Rel(root, p)
		return links[filepath.ToSlash(rel)], nil
	}
	return root
}

// What the session runs and everything it links stays, followed through links; the rest of usr/
// goes, with the links to it; lib/ is never touched.
func TestTrimKeepsWhatIsUsed(t *testing.T) {
	root := trimRoot(t, map[string][]string{
		"usr/lib/chromium/chromium":  {"libavcodec.so.62", "libnss3.so"},
		"usr/lib/libavcodec.so.62.1": {"libx265.so.215"},
		"usr/bin/cage":               {"libwlroots-0.20.so"},
		"usr/bin/gtk4-launch":        {"libgtk-4.so.1"},
		"usr/lib/libgtk-4.so.1.22":   {"libflite.so.2"},
	})
	freed, err := Trim(root)
	if err != nil {
		t.Fatal(err)
	}
	exists := func(rel string) bool { _, err := os.Lstat(filepath.Join(root, rel)); return err == nil }
	for _, rel := range []string{
		"usr/lib/chromium/chromium", "usr/lib/libavcodec.so.62.1", "usr/lib/libavcodec.so.62", "usr/lib/libx265.so.215",
		"usr/lib/libnss3.so", "usr/lib/libsoftokn3.so.133", // opened by name: kept though nothing links it
		"usr/bin/cage", "usr/lib/libwlroots-0.20.so", "usr/bin/patchelf",
		"lib/ld-musl-aarch64.so.1", "lib/libunused.so.1",
		"usr/share/fonts/dejavu/DejaVuSans.ttf", "usr/share/fonts/dejavu/DejaVuSans-Bold.ttf", "usr/share/fonts/dejavu/DejaVuSansMono.ttf",
	} {
		if !exists(rel) {
			t.Errorf("%s was removed", rel)
		}
	}
	for _, rel := range []string{
		"usr/bin/gtk4-launch", "usr/lib/libgtk-4.so.1.22", "usr/lib/libgtk-4.so.1", "usr/lib/libflite.so.2.2", "usr/lib/libflite.so.2",
		"usr/lib/gstreamer-1.0", "usr/share/icu", "usr/share/fonts/dejavu/DejaVuSerif.ttf", "usr/share/fonts/dejavu/DejaVuSansCondensed.ttf",
	} {
		if exists(rel) {
			t.Errorf("%s was kept", rel)
		}
	}
	if freed < 1000 {
		t.Errorf("freed %d bytes", freed)
	}
}

// A link out of the runtime is never followed or removed.
func TestTrimLeavesOutsideLinks(t *testing.T) {
	root := trimRoot(t, nil)
	if err := os.Symlink("../../../../outside", filepath.Join(root, "usr/lib/escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := Trim(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "usr/lib/escape")); err != nil {
		t.Error("a link pointing outside was removed")
	}
}
