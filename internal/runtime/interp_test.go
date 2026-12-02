package runtime

import (
	"debug/elf"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// The interpreter is moved to a path appended to the file; Go's ELF reader then sees the new one.
func TestSetInterpInPlace(t *testing.T) {
	p := filepath.Join(t.TempDir(), "prog")
	b := craft(2, binary.LittleEndian, etDyn, ptInterp)
	b[20] = 1 // e_version, which Go's reader checks
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	want := "/data/techo5-linux/browser/runtime/lib/ld-musl-aarch64.so.1"
	if err := SetInterpInPlace(p, want); err != nil {
		t.Fatal(err)
	}
	f, err := elf.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ph := f.Progs[0]
	got, _ := io.ReadAll(ph.Open())
	if string(got) != want+"\x00" {
		t.Errorf("interpreter %q", got)
	}
	if ph.Off%8 != 0 {
		t.Errorf("offset %d not aligned", ph.Off)
	}
}

// No PT_INTERP, or not a 64-bit little-endian file: an error, the file left as it was.
func TestSetInterpInPlaceRefuses(t *testing.T) {
	dir := t.TempDir()
	for name, b := range map[string][]byte{
		"static": craft(2, binary.LittleEndian, etExec, 1),
		"32-bit": craft(1, binary.LittleEndian, etDyn, ptInterp),
		"big":    craft(2, binary.BigEndian, etDyn, ptInterp),
	} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, b, 0o755)
		if err := SetInterpInPlace(p, "/x"); err == nil {
			t.Errorf("%s: no error", name)
		}
		if got, _ := os.ReadFile(p); len(got) != len(b) {
			t.Errorf("%s: changed", name)
		}
	}
}
