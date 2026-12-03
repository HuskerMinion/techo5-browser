package runtime

import (
	"context"
	"debug/elf"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// Runner runs a command to completion.
type Runner func(ctx context.Context, argv, env []string) error

// relocateDirs are searched for executables: the whole runtime, since programs also live in
// usr/libexec (Xorg), usr/lib/chromium (chrome's helpers) and other library folders.
var relocateDirs = []string{"."}

// RerootRPath rewrites the absolute entries of an RPATH/RUNPATH under root. $ORIGIN entries and entries
// already under root stay. changed says whether anything moved.
func RerootRPath(root, rpath string) (string, bool) {
	parts := strings.Split(rpath, ":")
	changed := false
	for i, p := range parts {
		if strings.HasPrefix(p, "/") && p != root && !strings.HasPrefix(p, root+"/") {
			parts[i] = filepath.Join(root, p)
			changed = true
		}
	}
	return strings.Join(parts, ":"), changed
}

// runPath is the rpath a relocated program gets: its own entries re-rooted, then the runtime's
// library folders. Without them a library the program opens later by name (Chromium's GPU process
// opening libEGL.so.1, Mesa's loader opening libgallium) falls through to the device's own
// /usr/lib, where TECHO5's 32-bit Mesa has the same names and fails with "Exec format error".
// musl searches the main program's rpath for everything loaded after it, so programs are enough.
func runPath(root, own string) string {
	lib := LibPath(root)
	if own == "" {
		return lib
	}
	rp, _ := RerootRPath(root, own)
	for _, p := range strings.Split(rp, ":") {
		if p == filepath.Join(root, "usr", "lib") {
			return rp // already has the runtime's folders
		}
	}
	return rp + ":" + lib
}

// rpathOf reads DT_RUNPATH, else DT_RPATH, of an ELF file.
func rpathOf(path string) string {
	f, err := elf.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	for _, tag := range []elf.DynTag{elf.DT_RUNPATH, elf.DT_RPATH} {
		if v, err := f.DynString(tag); err == nil && len(v) > 0 {
			return strings.Join(v, ":")
		}
	}
	return ""
}

// PatchelfCommand returns the command that sets path's interpreter (and, if rpath is not empty, its
// rpath), running the runtime's own patchelf through the runtime's loader.
func PatchelfCommand(root, path, rpath string) []string {
	argv := []string{
		Loader(root), "--library-path", LibPath(root), filepath.Join(root, "usr", "bin", "patchelf"),
		"--set-interpreter", Loader(root),
	}
	if rpath != "" {
		argv = append(argv, "--set-rpath", rpath)
	}
	return append(argv, path)
}

// notAProgram is a file never relocated: the loader itself (patching it breaks every program) and
// shared libraries, which musl's loader has its own interpreter entry in but which are not run.
func notAProgram(name string) bool {
	return strings.HasPrefix(name, "ld-musl-") || strings.HasSuffix(name, ".so") || strings.Contains(name, ".so.")
}

// FindExecutables lists the ELF programs under root that have an interpreter to relocate.
func FindExecutables(root string) ([]string, error) {
	var out []string
	patchelf := filepath.Join(root, "usr", "bin", "patchelf")
	for _, d := range relocateDirs {
		base := filepath.Join(root, filepath.FromSlash(d))
		err := filepath.WalkDir(base, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if e.IsDir() || !e.Type().IsRegular() || p == patchelf || notAProgram(e.Name()) {
				return nil
			}
			if fi, err := e.Info(); err != nil || fi.Mode().Perm()&0o111 == 0 {
				return nil
			}
			if ok, _ := FileHasInterp(p); ok {
				out = append(out, p)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Relocate points every executable's interpreter at the runtime's own loader, and re-roots absolute
// rpaths. The runtime's patchelf itself is left alone: it is always run through the loader.
func Relocate(ctx context.Context, root string, run Runner) (int, error) {
	files, err := FindExecutables(root)
	if err != nil {
		return 0, err
	}
	for _, f := range files {
		// Some programs come read-only (Xorg.wrap is 0555): patchelf rewrites the file in place.
		if fi, err := os.Stat(f); err == nil && fi.Mode().Perm()&0o200 == 0 {
			if err := os.Chmod(f, fi.Mode().Perm()|0o200); err != nil {
				return 0, err
			}
		}
		rp := runPath(root, rpathOf(f))
		if err := run(ctx, PatchelfCommand(root, f, rp), nil); err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err() // stopping: not a patchelf failure to work around
			}
			// patchelf holds the whole file in memory twice over; Chromium's does not fit on a 1 GB
			// Show. Setting the interpreter alone needs none, and those Shows have no GPU for the
			// rpath to matter.
			if ierr := SetInterpInPlace(f, Loader(root)); ierr != nil {
				return 0, fmt.Errorf("%w (and in place: %v)", err, ierr)
			}
			slog.Warn("browser runtime: patchelf failed; interpreter set in place, no rpath", "file", filepath.Base(f), "err", err)
		}
	}
	return len(files), nil
}
