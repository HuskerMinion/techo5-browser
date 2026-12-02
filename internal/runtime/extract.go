package runtime

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Bounds on what one archive may unpack to: the bootstrap is about 10 MB in a few hundred files.
const (
	maxFileSize  = 1 << 30
	maxTotalSize = 2 << 30
	maxEntries   = 100000
)

// ExtractTarGz unpacks a tar.gz into root. It skips, with no error, entries with absolute or ".."
// names, device nodes, FIFOs, and links (symbolic or hard) that would point outside root. It never
// writes through a symlink: a parent that is a symlink is refused.
func ExtractTarGz(r io.Reader, root string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	var total int64
	for entries := 0; ; entries++ {
		if entries >= maxEntries {
			return fmt.Errorf("extract: more than %d entries", maxEntries)
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if name == "." || path.IsAbs(h.Name) || name == ".." || strings.HasPrefix(name, "../") {
			continue
		}
		dst := filepath.Join(root, filepath.FromSlash(name))
		if err := noSymlinkParent(root, filepath.Dir(dst)); err != nil {
			return err
		}
		mode := os.FileMode(h.Mode).Perm()
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, mode|0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if total += h.Size; h.Size > maxFileSize || total > maxTotalSize {
				return fmt.Errorf("extract: %s is too large", name)
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			os.Remove(dst)
			f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode|0o200)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, io.LimitReader(tr, h.Size)); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			os.Chmod(dst, mode|0o200)
		case tar.TypeSymlink:
			if !linkInside(name, h.Linkname) {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			os.Remove(dst)
			if err := os.Symlink(h.Linkname, dst); err != nil {
				return err
			}
		case tar.TypeLink:
			target := path.Clean(strings.TrimPrefix(h.Linkname, "./"))
			if path.IsAbs(h.Linkname) || target == ".." || strings.HasPrefix(target, "../") {
				continue
			}
			src := filepath.Join(root, filepath.FromSlash(target))
			if noSymlinkParent(root, filepath.Dir(src)) != nil {
				continue
			}
			if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			os.Remove(dst)
			if err := os.Link(src, dst); err != nil {
				return err
			}
		default: // device nodes, FIFOs, extended headers we do not use
		}
	}
}

// linkInside reports whether a symlink at name (relative to the root) pointing to target stays inside
// the root. An absolute target is read relative to the runtime's root, as inside a chroot, so it is
// inside as long as it does not climb out with "..".
func linkInside(name, target string) bool {
	if target == "" {
		return false
	}
	depth := 0
	if !path.IsAbs(target) {
		depth = strings.Count(path.Dir(name), "/") + 1
		if path.Dir(name) == "." {
			depth = 0
		}
	} else {
		target = target[1:]
	}
	for _, part := range strings.Split(target, "/") {
		switch part {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return false
			}
		default:
			depth++
		}
	}
	return true
}

func noSymlinkParent(root, dir string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." {
		return err
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("extract: %s is a symlink; refusing to write through it", cur)
		}
	}
	return nil
}
