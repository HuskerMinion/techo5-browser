package runtime

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Board is the display path a runtime is for: which packages it installs and the marker it carries.
// The full install (BoardFull) is every package Packages pulls in, through apk add; a board install
// fetches only its own list (packages_board.go) and extracts it, and falls back to the full install
// when what it fetched does not hold together (a later Alpine package needing a library the list
// lacks), so the browser never fails to start for being installed lean.
type Board string

const (
	BoardFull  Board = ""
	BoardDRM   Board = "drm"
	BoardFBDev Board = "fbdev"
)

// version is the marker an install for b carries: a runtime made for another board, or for none, is
// installed again.
func (b Board) version() string {
	if b == BoardFull {
		return Version
	}
	return Version + "-" + string(b)
}

// minFree is the free space a board's install needs: what the add-on's folder held at most while it
// installed on a unit (an Echo Show 5 2nd gen on 6.18: 778 MB; an Echo Spot: the 483 MB runtime with
// its downloads going as they unpack), with room to spare. The full install needs MinFree.
func (b Board) minFree() uint64 {
	switch b {
	case BoardDRM:
		return 1000 << 20
	case BoardFBDev:
		return 750 << 20
	}
	return MinFree
}

func (b Board) packages() []string {
	switch b {
	case BoardDRM:
		return PackagesDRM
	case BoardFBDev:
		return PackagesFBDev
	}
	return nil
}

// required are the files a board's session starts or loads by path (session.go): an install that
// lacks one is not a board install, whatever its libraries say.
func (b Board) required() []string {
	common := []string{"usr/lib/chromium/chromium"}
	switch b {
	case BoardDRM:
		return append(common, "usr/bin/cage", "usr/bin/wlr-randr", "usr/bin/wtype")
	case BoardFBDev:
		return append(common, "usr/libexec/Xorg", "usr/lib/xorg/modules/drivers/fbdev_drv.so",
			"usr/bin/xdotool", "usr/bin/xkbcomp")
	}
	return common
}

// skipRoots are files of a board's packages its session never loads, whose libraries the board's
// list leaves out: Xorg's GPU driver, glamor and GLX on the fbdev boards (Xorg runs the fbdev driver
// with GLX off, session.XorgConf).
func (b Board) skipRoots() map[string]bool {
	if b == BoardFBDev {
		return map[string]bool{"modesetting_drv.so": true, "libglamoregl.so": true, "libglx.so": true}
	}
	return nil
}

// BoardInstaller says how to run the bootstrap's apk for a board install: start an empty user-mode
// database, fetch exactly the named packages (no dependencies), and extract package files, each
// checked against the root's Alpine keys.
type BoardInstaller interface {
	InitCommand(bootstrap, rt string) []string
	UpdateCommand(bootstrap, rt string) []string
	FetchCommand(bootstrap, rt, out string, pkgs []string) []string
	ExtractCommand(bootstrap, rt string, files []string) []string
}

func (LoaderInstaller) apk(bootstrap string) []string {
	return []string{Loader(bootstrap), "--library-path", LibPath(bootstrap), filepath.Join(bootstrap, "sbin", "apk")}
}

func (l LoaderInstaller) InitCommand(bootstrap, rt string) []string {
	return append(l.apk(bootstrap), "--root", rt, "--initdb", "--usermode", "--scripts=no", "--arch", Arch, "add")
}

func (l LoaderInstaller) UpdateCommand(bootstrap, rt string) []string {
	return append(l.apk(bootstrap), "--root", rt, "--arch", Arch, "update")
}

func (l LoaderInstaller) FetchCommand(bootstrap, rt, out string, pkgs []string) []string {
	return append(append(l.apk(bootstrap), "--root", rt, "--arch", Arch, "fetch", "--output", out), pkgs...)
}

// ExtractCommand checks each file's signature against the keys in rt (PrepareRoot copied Alpine's
// there) and refuses any that is unsigned, signed by another key or damaged.
func (l LoaderInstaller) ExtractCommand(bootstrap, rt string, files []string) []string {
	return append(append(l.apk(bootstrap), "--root", rt, "extract", "--destination", rt), files...)
}

// extractBatch is how many package files one apk extract unpacks.
const extractBatch = 8

// installBoard installs pkgs into the prepared root rt by fetch and extract, and records every file
// with the SHA-1 its package carries (lib/apk/db/installed, as apk add would), so Verify checks a
// board install as it checks a full one.
func (m *Manager) installBoard(ctx context.Context, run Runner, inst BoardInstaller, pkgs []string, log *slog.Logger) error {
	env := []string{"HOME=" + m.Data}
	if err := run(ctx, inst.InitCommand(m.bootstrap(), m.Root()), env); err != nil {
		return fmt.Errorf("runtime: apk database: %w", err)
	}
	if err := run(ctx, inst.UpdateCommand(m.bootstrap(), m.Root()), env); err != nil {
		return fmt.Errorf("runtime: apk update: %w", err)
	}
	pk := filepath.Join(m.Data, "dl", "pkgs")
	if err := os.MkdirAll(pk, 0o755); err != nil {
		return err
	}
	if err := run(ctx, inst.FetchCommand(m.bootstrap(), m.Root(), pk, pkgs), env); err != nil {
		return fmt.Errorf("runtime: apk fetch: %w", err)
	}
	files, err := filepath.Glob(filepath.Join(pk, "*.apk"))
	if err != nil || len(files) == 0 {
		return errors.New("runtime: apk fetch left no packages")
	}
	sort.Strings(files)
	// A few packages at a time, each package file deleted once it is unpacked and recorded: the
	// downloads and the unpacked runtime never sit in the add-on's folder together, which echod
	// holds to its listed size plus a margin (a DRM board: 317 MB of packages, 740 MB unpacked).
	var other []string
	for len(files) > 0 {
		batch := files[:min(extractBatch, len(files))]
		files = files[len(batch):]
		if err := run(ctx, inst.ExtractCommand(m.bootstrap(), m.Root(), batch), env); err != nil {
			return fmt.Errorf("runtime: apk extract: %w", err)
		}
		for _, f := range batch {
			name, ver, err := recordPackage(m.Root(), f)
			if err != nil {
				return fmt.Errorf("runtime: recording %s: %w", filepath.Base(f), err)
			}
			if want, ok := analyzedVersions[name]; ok && want != ver {
				other = append(other, name+" "+ver+" (lists made from "+want+")")
			}
			if err := os.Remove(f); err != nil {
				return err
			}
		}
	}
	if len(other) > 0 {
		log.Warn("browser runtime: packages differ from the versions the board lists were made from",
			"count", len(other), "first", other[0])
	}
	return os.RemoveAll(pk)
}

// recordPackage appends the package file f's record to root's lib/apk/db/installed: its name and
// version, and each regular file with the SHA-1 apk keeps for it (the APK-TOOLS.checksum.SHA1 its
// signed contents carry). It returns the name and version.
func recordPackage(root, f string) (name, ver string, err error) {
	r, err := os.Open(f)
	if err != nil {
		return "", "", err
	}
	defer r.Close()
	zr, err := gzip.NewReader(bufio.NewReader(r)) // a .apk is several gzip members in a row: read as one
	if err != nil {
		return "", "", err
	}
	type file struct{ dir, base, sum string }
	var fs []file
	// The signature, the control files and the contents are tar sections one after another, each may
	// end with its own end marker: read on with a new reader until one finds nothing.
	tr := tar.NewReader(zr)
	for entries := 0; ; {
		h, err := tr.Next()
		if err == io.EOF {
			if entries == 0 {
				break
			}
			tr, entries = tar.NewReader(zr), 0
			continue
		}
		if err != nil {
			return "", "", err
		}
		entries++
		switch {
		case h.Name == ".PKGINFO":
			b, err := io.ReadAll(io.LimitReader(tr, 1<<20))
			if err != nil {
				return "", "", err
			}
			for _, l := range strings.Split(string(b), "\n") {
				k, v, ok := strings.Cut(l, " = ")
				switch {
				case ok && k == "pkgname":
					name = v
				case ok && k == "pkgver":
					ver = v
				}
			}
		case strings.HasPrefix(h.Name, "."):
			// the signature and the control files
		case h.Typeflag == tar.TypeReg:
			hx := h.PAXRecords["APK-TOOLS.checksum.SHA1"]
			sum, err := hex.DecodeString(hx)
			if err != nil || len(sum) != 20 {
				continue // apk keeps no checksum for it: Verify skips it too
			}
			clean := path.Clean(h.Name)
			fs = append(fs, file{path.Dir(clean), path.Base(clean), base64.StdEncoding.EncodeToString(sum)})
		}
	}
	if name == "" || ver == "" {
		return "", "", errors.New("no name or version in .PKGINFO")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "P:%s\nV:%s\n", name, ver)
	dir := ""
	for _, x := range fs {
		if x.dir != dir {
			dir = x.dir
			fmt.Fprintf(&b, "F:%s\n", dir)
		}
		fmt.Fprintf(&b, "R:%s\nZ:Q1%s\n", x.base, x.sum)
	}
	b.WriteString("\n")
	db := filepath.Join(root, "lib", "apk", "db", "installed")
	if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
		return "", "", err
	}
	out, err := os.OpenFile(db, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return "", "", err
	}
	if _, err := out.WriteString(b.String()); err != nil {
		out.Close()
		return "", "", err
	}
	return name, ver, out.Close()
}

// MissingLibraries lists what a board install lacks: each file its session starts (required), each
// library a kept program or library links that the root does not have (with one file that needs
// it), and each kept program or library that cannot be read.
func MissingLibraries(root string, b Board) (map[string]string, error) {
	t := trimmer{root: root, byName: map[string][]string{}}
	if err := t.scan(); err != nil {
		return nil, err
	}
	skip := b.skipRoots()
	var roots []string
	for _, r := range t.roots() {
		if !skip[filepath.Base(r)] {
			roots = append(roots, r)
		}
	}
	missing := map[string]string{}
	for _, rel := range b.required() {
		// A link is followed inside the runtime (an absolute target is a runtime path), never on the host.
		target, ok := t.resolve(rel)
		if !ok {
			missing[rel] = "the " + string(b) + " session: a link out of the runtime"
			continue
		}
		if why := requiredProblem(filepath.Join(root, filepath.FromSlash(target)), strings.HasSuffix(rel, ".so")); why != "" {
			missing[rel] = "the " + string(b) + " session: " + why
		}
	}
	for rel := range t.closure(roots) {
		libs, err := neededOf(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			missing[rel] = "unreadable: " + err.Error()
			continue
		}
		for _, l := range libs {
			if len(t.byName[l]) == 0 {
				missing[l] = rel
			}
		}
	}
	return missing, nil
}

// requiredProblem says why a file a session starts cannot be used, or "" when it can: it must be a
// regular ELF file (links are resolved by the caller), and a program, unlike a module (named .so
// where the session loads it), must be executable.
// An ELF file that cannot be parsed is caught later, by the library walk.
func requiredProblem(path string, module bool) string {
	fi, err := os.Stat(path)
	switch {
	case err != nil:
		return "missing"
	case !fi.Mode().IsRegular():
		return "not a regular file"
	case !isELF(path):
		return "not an ELF file"
	case !module && fi.Mode().Perm()&0o111 == 0:
		return "not executable"
	}
	return ""
}
