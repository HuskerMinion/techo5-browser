package runtime

import (
	"debug/elf"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Trim removes what a browser session never uses from a fresh install: Alpine's packages pull in
// encoders' tools, GTK 4, GStreamer, PipeWire, speech synthesis and more that Chromium, cage and
// Xorg do not load. What stays is worked out, not listed: every program the session runs and
// every library they link, followed to the end, plus the few libraries Chromium opens by name
// (keepLibs). Only usr/ is trimmed; lib/, bin/ and sbin/ (musl, busybox, apk) are left whole.
// It returns the bytes freed.
func Trim(root string) (int64, error) {
	t := trimmer{root: root, byName: map[string][]string{}}
	if err := t.scan(); err != nil {
		return 0, err
	}
	keep := t.closure(t.roots())
	var freed int64
	for _, rel := range t.elfs {
		if keep[rel] || !strings.HasPrefix(rel, "usr/") {
			continue
		}
		n, err := remove(filepath.Join(root, rel))
		if err != nil {
			return freed, err
		}
		freed += n
	}
	for _, pattern := range trimData {
		matches, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(pattern)))
		if err != nil {
			return freed, err
		}
		for _, m := range matches {
			n, err := remove(m)
			if err != nil {
				return freed, err
			}
			freed += n
		}
	}
	return freed, removeDanglingLinks(filepath.Join(root, "usr"))
}

// keepDirs hold programs and plugins that are loaded by path, not linked: all of each is kept.
var keepDirs = []string{
	"usr/lib/chromium/", "usr/lib/xorg/", "usr/lib/dri/", "usr/lib/gbm/", "usr/libexec/",
	"usr/lib/gdk-pixbuf-2.0/", "usr/lib/gio/", "usr/lib/alsa-lib/", "lib/", "bin/", "sbin/",
}

// keepPrograms are the runtime's programs the launcher or the session runs.
var keepPrograms = []string{"cage", "seatd", "wlr-randr", "xkbcomp", "xdotool", "wtype", "patchelf"}

// keepLibs are libraries Chromium opens by name rather than linking (seen in a live session's maps:
// GTK 3, NSS's modules, SQLite, Wayland's cursor and EGL helpers), and the graphics and media ones
// it may open on another display path. A name is kept if it starts with one of these.
var keepLibs = []string{
	"libgtk-3.so", "libgdk-3.so", "libcairo-gobject.so", "libXcursor.so", "libwayland-",
	"libnss", "libsoftokn3.so", "libfreebl", "libsqlite3.so", "libEGL", "libGLES", "libGL.so",
	"libgbm.so", "libva", "libvdpau.so", "libvulkan.so", "libpulse", "libasound.so", "libX",
	"libxkbcommon", "libdrm", "libudev.so",
}

// trimData is data no kept program reads: ICU's data (no ICU library is kept; Chromium has its
// own), libmagic's database, development files, and the DejaVu faces pages fall back from.
var trimData = []string{
	"usr/share/icu", "usr/share/misc/magic.mgc", "usr/share/directfb-*", "usr/share/libcamera",
	"usr/share/iso-codes", "usr/share/aclocal", "usr/share/gtk-4.0", "usr/share/doc", "usr/share/man",
	"usr/share/info", "usr/share/gir-1.0", "usr/include", "usr/lib/girepository-1.0",
	"usr/lib/gstreamer-1.0", "usr/lib/pkgconfig",
	"usr/share/fonts/dejavu/DejaVuSerif*", "usr/share/fonts/dejavu/DejaVu*Condensed*",
	"usr/share/fonts/dejavu/DejaVuSans-ExtraLight.ttf", "usr/share/fonts/dejavu/DejaVuMathTeXGyre.ttf",
	"usr/share/fonts/dejavu/DejaVuSans-BoldOblique.ttf", "usr/share/fonts/dejavu/DejaVuSansMono-*Oblique.ttf",
}

// neededOf lists the libraries an ELF file links (its DT_NEEDED entries).
var neededOf = func(path string) ([]string, error) {
	f, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	libs, err := f.ImportedLibraries()
	if errors.Is(err, elf.ErrNoSymbols) {
		return nil, nil
	}
	return libs, err
}

type trimmer struct {
	root   string
	elfs   []string            // regular ELF files, root-relative with slashes
	byName map[string][]string // a file name or a link's name -> the ELF files it is
}

func (t *trimmer) scan() error {
	var links []string
	err := filepath.WalkDir(t.root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(t.root, p)
		rel = filepath.ToSlash(rel)
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			links = append(links, rel)
		case e.Type().IsRegular() && isELF(p):
			t.elfs = append(t.elfs, rel)
			t.byName[e.Name()] = append(t.byName[e.Name()], rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	isELFRel := map[string]bool{}
	for _, rel := range t.elfs {
		isELFRel[rel] = true
	}
	for _, l := range links {
		if target, ok := t.resolve(l); ok && isELFRel[target] {
			name := filepath.Base(l)
			t.byName[name] = append(t.byName[name], target)
		}
	}
	return nil
}

// resolve follows a link inside the runtime: absolute targets are taken as runtime paths (the
// runtime is a root of its own). It gives up outside the runtime or after a few hops.
func (t *trimmer) resolve(rel string) (string, bool) {
	for range 8 {
		target, err := os.Readlink(filepath.Join(t.root, filepath.FromSlash(rel)))
		if err != nil {
			return rel, true // not a link: the end of the chain
		}
		if strings.HasPrefix(target, "/") {
			rel = filepath.ToSlash(filepath.Clean(strings.TrimPrefix(target, "/")))
		} else {
			rel = filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(rel), target)))
		}
		if rel == ".." || strings.HasPrefix(rel, "../") {
			return "", false
		}
	}
	return "", false
}

func (t *trimmer) roots() []string {
	var out []string
	for _, rel := range t.elfs {
		name := filepath.Base(rel)
		switch {
		case hasAnyPrefix(rel, keepDirs), hasAnyPrefix(name, keepLibs):
			out = append(out, rel)
		case strings.HasPrefix(rel, "usr/bin/") || strings.HasPrefix(rel, "usr/sbin/"):
			for _, p := range keepPrograms {
				if name == p {
					out = append(out, rel)
				}
			}
		}
	}
	for _, p := range keepPrograms {
		out = append(out, t.byName[p]...) // reached by a link (usr/bin/x -> ../lib/...)
	}
	return out
}

func (t *trimmer) closure(roots []string) map[string]bool {
	keep := map[string]bool{}
	todo := append([]string(nil), roots...)
	for len(todo) > 0 {
		rel := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if keep[rel] {
			continue
		}
		keep[rel] = true
		libs, err := neededOf(filepath.Join(t.root, filepath.FromSlash(rel)))
		if err != nil {
			continue // unreadable: kept itself, its needs unknown (nothing is removed for it)
		}
		for _, l := range libs {
			todo = append(todo, t.byName[l]...)
		}
	}
	return keep
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func isELF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	_, err = io.ReadFull(f, magic[:])
	return err == nil && string(magic[:]) == "\x7fELF"
}

// remove deletes a file or a folder and returns the bytes it held.
func remove(path string) (int64, error) {
	var n int64
	err := filepath.WalkDir(path, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if e.Type().IsRegular() {
			if fi, err := e.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, os.RemoveAll(path)
}

// removeDanglingLinks deletes links under dir whose target is gone (a trimmed library's sonames).
func removeDanglingLinks(dir string) error {
	root := filepath.Dir(dir)
	t := trimmer{root: root}
	return filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		target, ok := t.resolve(filepath.ToSlash(rel))
		if !ok {
			return nil // points outside the runtime: not ours to judge
		}
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(target))); errors.Is(err, fs.ErrNotExist) {
			return os.Remove(p)
		}
		return nil
	})
}
