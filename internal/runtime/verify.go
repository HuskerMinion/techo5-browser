package runtime

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// DamagedError lists installed files whose contents are not what apk installed.
type DamagedError struct{ Files []string }

func (e *DamagedError) Error() string {
	more := ""
	files := e.Files
	if len(files) > 5 {
		files, more = files[:5], fmt.Sprintf(" and %d more", len(e.Files)-5)
	}
	return "runtime: damaged after install: " + strings.Join(files, ", ") + more
}

// Verify checks every file apk installed under root against the SHA-1 apk recorded for it
// (lib/apk/db/installed, "Z:Q1<base64>"), read back from storage rather than from the page cache:
// an install on a Show 5 once left one 4 KB page of Chromium blank, which made it crash at start
// with "illegal instruction". Links and files apk keeps no checksum for are skipped. It returns a
// *DamagedError naming what does not match or is missing.
func Verify(root string) error {
	db, err := os.Open(filepath.Join(root, "lib", "apk", "db", "installed"))
	if err != nil {
		return fmt.Errorf("runtime: verifying: %w", err)
	}
	defer db.Close()
	var bad []string
	dir, file := "", ""
	sc := bufio.NewScanner(db)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if len(line) < 2 || line[1] != ':' {
			continue
		}
		switch v := line[2:]; line[0] {
		case 'P':
			dir, file = "", ""
		case 'F':
			dir, file = v, ""
		case 'R':
			file = v
		case 'Z':
			if file == "" || !strings.HasPrefix(v, "Q1") {
				continue
			}
			want, err := base64.StdEncoding.DecodeString(v[2:])
			if err != nil || len(want) != sha1.Size {
				continue
			}
			rel := filepath.ToSlash(filepath.Join(dir, file))
			if ok, err := fileMatches(filepath.Join(root, filepath.FromSlash(rel)), want); err != nil || !ok {
				bad = append(bad, rel)
			}
			file = ""
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("runtime: verifying: %w", err)
	}
	if len(bad) > 0 {
		return &DamagedError{Files: bad}
	}
	return nil
}

// fileMatches hashes path from storage: it is flushed and its cached pages dropped first. A link
// matches (apk's checksum for one is of its target name, not worth checking here).
func fileMatches(path string, want []byte) (bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return true, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	f.Sync()
	dropCache(f)
	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return string(h.Sum(nil)) == string(want), nil
}

// dropCache asks the kernel to drop f's cached pages (POSIX_FADV_DONTNEED), so the next read comes
// from storage. Best effort: an error leaves the cached copy, which is still checked.
func dropCache(f *os.File) {
	unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
}
