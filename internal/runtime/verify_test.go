package runtime

import (
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func q1(b string) string {
	h := sha1.Sum([]byte(b))
	return "Q1" + base64.StdEncoding.EncodeToString(h[:])
}

// Files are checked against apk's database: a changed or missing one is named, a good one and a link
// are not, and a file with no checksum is skipped.
func TestVerify(t *testing.T) {
	root := t.TempDir()
	put := func(rel, body string) {
		p := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("usr/lib/chromium/chromium", "chromium, with one page blanked")
	put("usr/lib/libgood.so.1", "good")
	put("usr/bin/nosum", "anything")
	os.Symlink("libgood.so.1", filepath.Join(root, "usr/lib/libgood.so"))
	db := "C:Q1x\nP:chromium\nV:1\nF:usr/lib/chromium\nR:chromium\na:0:0:755\nZ:" + q1("chromium") + "\n\n" +
		"P:good\nF:usr/lib\nR:libgood.so.1\nZ:" + q1("good") + "\nR:libgood.so\nZ:" + q1("libgood.so.1") +
		"\nR:libgone.so.2\nZ:" + q1("gone") + "\nF:usr/bin\nR:nosum\n\n"
	put("lib/apk/db/installed", db)
	err := Verify(root)
	var d *DamagedError
	if !errors.As(err, &d) {
		t.Fatalf("got %v", err)
	}
	slices.Sort(d.Files)
	if want := []string{"usr/lib/chromium/chromium", "usr/lib/libgone.so.2"}; !slices.Equal(d.Files, want) {
		t.Errorf("damaged %v, want %v", d.Files, want)
	}
	put("usr/lib/chromium/chromium", "chromium")
	put("usr/lib/libgone.so.2", "gone")
	if err := Verify(root); err != nil {
		t.Errorf("all good: %v", err)
	}
}
