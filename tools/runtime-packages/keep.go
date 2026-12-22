//go:build ignore

// measure: which ELF files the Browser runtime's trim keeps under a profile (same rules as
// techo5-browser internal/runtime/trim.go: kept dirs, kept programs, libraries opened by name, and
// every DT_NEEDED followed). Prints kept ELF paths, one per line.
package main

import (
	"debug/elf"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	root, profile := os.Args[1], os.Args[2]
	keepDirs := []string{"usr/lib/chromium/", "usr/libexec/", "usr/lib/gdk-pixbuf-2.0/", "usr/lib/gio/", "usr/lib/alsa-lib/", "lib/", "bin/", "sbin/"}
	keepPrograms := []string{"patchelf"}
	keepLibs := []string{"libgtk-3.so", "libgdk-3.so", "libcairo-gobject.so", "libXcursor.so",
		"libnss", "libsoftokn3.so", "libfreebl", "libsqlite3.so", "libva", "libvdpau.so", "libvulkan.so",
		"libpulse", "libasound.so", "libX", "libxkbcommon", "libdrm", "libudev.so"}
	gpu := []string{"libEGL", "libGLES", "libGL.so", "libgbm.so", "libwayland-"}
	switch profile {
	case "all":
		keepDirs = append(keepDirs, "usr/lib/xorg/", "usr/lib/dri/", "usr/lib/gbm/")
		keepPrograms = append(keepPrograms, "cage", "seatd", "wlr-randr", "xkbcomp", "xdotool", "wtype")
		keepLibs = append(keepLibs, gpu...)
	case "drm":
		keepDirs = append(keepDirs, "usr/lib/dri/", "usr/lib/gbm/")
		keepPrograms = append(keepPrograms, "cage", "seatd", "wlr-randr", "wtype")
		keepLibs = append(keepLibs, gpu...)
	case "fbdev":
		keepDirs = append(keepDirs, "usr/lib/xorg/")
		keepPrograms = append(keepPrograms, "xkbcomp", "xdotool", "Xorg")
	}
	var elfs, links []string
	byName := map[string][]string{}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if d.Type()&fs.ModeSymlink != 0 {
			links = append(links, filepath.ToSlash(rel))
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		var m [4]byte
		f.Read(m[:])
		f.Close()
		if string(m[:]) != "\x7fELF" {
			return nil
		}
		elfs = append(elfs, rel)
		byName[d.Name()] = append(byName[d.Name()], rel)
		return nil
	})
	isELF := map[string]bool{}
	for _, rel := range elfs {
		isELF[rel] = true
	}
	for _, l := range links { // a link provides a name only when it ends at a scanned ELF file
		if t, ok := resolveIn(root, l); ok && isELF[t] {
			byName[filepath.Base(l)] = append(byName[filepath.Base(l)], t)
		}
	}
	has := func(s string, ps []string) bool {
		for _, p := range ps {
			if strings.HasPrefix(s, p) {
				return true
			}
		}
		return false
	}
	var todo []string
	for _, rel := range elfs {
		name := filepath.Base(rel)
		if strings.HasPrefix(rel, "usr/libexec/libcamera/") {
			continue // the browser never opens a camera
		}
		if profile == "fbdev" && (name == "modesetting_drv.so" || name == "libglamoregl.so" || name == "libglx.so") {
			continue // the fbdev boards run Xorg's fbdev driver: no GPU driver, no glamor
		}
		if has(rel, keepDirs) || has(name, keepLibs) {
			todo = append(todo, rel)
		}
		if strings.HasPrefix(rel, "usr/bin/") || strings.HasPrefix(rel, "usr/sbin/") || strings.HasPrefix(rel, "usr/libexec/") {
			for _, k := range keepPrograms {
				if name == k {
					todo = append(todo, rel)
				}
			}
		}
	}
	for _, k := range keepPrograms {
		todo = append(todo, byName[k]...)
	}
	keep := map[string]bool{}
	for len(todo) > 0 {
		rel := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if keep[rel] {
			continue
		}
		keep[rel] = true
		f, err := elf.Open(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		libs, _ := f.ImportedLibraries()
		f.Close()
		for _, l := range libs {
			todo = append(todo, byName[l]...)
		}
	}
	missing := map[string]string{}
	for rel := range keep {
		if f, err := elf.Open(filepath.Join(root, rel)); err == nil {
			libs, _ := f.ImportedLibraries()
			f.Close()
			for _, l := range libs {
				if len(byName[l]) == 0 {
					missing[l] = rel
				}
			}
		}
		if os.Getenv("MISSING") == "" {
			fmt.Println(rel)
		}
	}
	if os.Getenv("MISSING") != "" {
		for l, by := range missing {
			fmt.Println("MISSING", l, "needed by", by)
		}
	}
	fmt.Fprintln(os.Stderr, "elfs", len(elfs), "kept", len(keep))
}

// resolveIn follows a link inside the runtime as trim.go does: an absolute target is a runtime path
// (the runtime is a root of its own), and a target outside the runtime or a long chain is dropped.
func resolveIn(root, rel string) (string, bool) {
	for range 8 {
		target, err := os.Readlink(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return rel, true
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
