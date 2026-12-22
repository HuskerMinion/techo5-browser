package runtime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// apkFile builds a package file as Alpine's are: gzip members one after another, a signature
// section and a control section with no end marker, then the contents with one, every regular file
// carrying APK-TOOLS.checksum.SHA1.
func apkFile(t *testing.T, name, ver string, files map[string]string) []byte {
	t.Helper()
	var out bytes.Buffer
	section := func(write func(tw *tar.Writer), end bool) {
		var raw bytes.Buffer
		tw := tar.NewWriter(&raw)
		write(tw)
		if end {
			tw.Close()
		} else {
			tw.Flush()
		}
		zw := gzip.NewWriter(&out)
		zw.Write(raw.Bytes())
		zw.Close()
	}
	section(func(tw *tar.Writer) {
		tw.WriteHeader(&tar.Header{Name: ".SIGN.RSA.key.rsa.pub", Size: 3, Mode: 0o644, Typeflag: tar.TypeReg})
		tw.Write([]byte("sig"))
	}, false)
	section(func(tw *tar.Writer) {
		info := "pkgname = " + name + "\npkgver = " + ver + "\n"
		tw.WriteHeader(&tar.Header{Name: ".PKGINFO", Size: int64(len(info)), Mode: 0o644, Typeflag: tar.TypeReg})
		tw.Write([]byte(info))
	}, false)
	section(func(tw *tar.Writer) {
		names := make([]string, 0, len(files))
		for n := range files {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			body := files[n]
			sum := sha1.Sum([]byte(body))
			tw.WriteHeader(&tar.Header{Name: n, Size: int64(len(body)), Mode: 0o644, Typeflag: tar.TypeReg,
				Format: tar.FormatPAX, PAXRecords: map[string]string{"APK-TOOLS.checksum.SHA1": hex.EncodeToString(sum[:])}})
			tw.Write([]byte(body))
		}
	}, true)
	return out.Bytes()
}

func TestRecordPackageWritesWhatVerifyChecks(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{"usr/bin/tool": "program", "usr/share/tool/data": "data"}
	pkg := filepath.Join(t.TempDir(), "tool-1.0-r0.apk")
	os.WriteFile(pkg, apkFile(t, "tool", "1.0-r0", files), 0o644)
	name, ver, err := recordPackage(root, pkg)
	if err != nil || name != "tool" || ver != "1.0-r0" {
		t.Fatalf("recordPackage = %q %q %v", name, ver, err)
	}
	for rel, body := range files {
		os.MkdirAll(filepath.Join(root, filepath.Dir(rel)), 0o755)
		os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644)
	}
	if err := Verify(root); err != nil {
		t.Fatalf("Verify on the recorded files: %v", err)
	}
	os.WriteFile(filepath.Join(root, "usr/bin/tool"), []byte("damaged"), 0o644)
	var d *DamagedError
	if err := Verify(root); !errors.As(err, &d) || !slices.Contains(d.Files, "usr/bin/tool") {
		t.Fatalf("Verify missed a damaged file: %v", err)
	}
}

// boardRun is a fake apk: fetch drops the packages into --output, extract writes their files into
// --destination (as apk would, after checking them).
type boardRun struct {
	t     *testing.T
	pkgs  map[string][]byte // file name -> package file
	cmds  [][]string
	files map[string]map[string]string
	fail  string // a step to fail: "fetch", "extract"
}

func (b *boardRun) run(_ context.Context, argv, _ []string) error {
	b.cmds = append(b.cmds, argv)
	at := func(flag string) string {
		for i, a := range argv {
			if a == flag && i+1 < len(argv) {
				return argv[i+1]
			}
		}
		return ""
	}
	switch {
	case slices.Contains(argv, "fetch"):
		if b.fail == "fetch" {
			return errors.New("ERROR: unable to select packages")
		}
		for n, body := range b.pkgs {
			os.WriteFile(filepath.Join(at("--output"), n), body, 0o644)
		}
	case slices.Contains(argv, "extract"):
		if b.fail == "extract" {
			return errors.New("UNTRUSTED signature")
		}
		dst := at("--destination")
		for _, fs := range b.files {
			for rel, body := range fs {
				os.MkdirAll(filepath.Join(dst, filepath.Dir(rel)), 0o755)
				os.WriteFile(filepath.Join(dst, rel), []byte(body), 0o644)
			}
		}
	}
	return nil
}

func newBoardMgr(t *testing.T, br *boardRun, missing map[string]string) *Manager {
	return &Manager{
		Data: t.TempDir(), Source: fakeSource{t}, Packages: []string{"chromium", "cage"}, Board: BoardFBDev,
		Free:    func(string) (uint64, error) { return 5 << 30, nil },
		Verify:  func(string) error { return nil },
		Run:     br.run,
		Missing: func(string, Board) (map[string]string, error) { return missing, nil },
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func newBoardRun(t *testing.T) *boardRun {
	files := map[string]map[string]string{"tool": {"usr/bin/tool": "program"}}
	return &boardRun{t: t, files: files, pkgs: map[string][]byte{
		"tool-1.0-r0.apk": apkFile(t, "tool", "1.0-r0", files["tool"]),
	}}
}

func TestBoardInstallFetchesOnlyTheListAndChecksSignatures(t *testing.T) {
	br := newBoardRun(t)
	m := newBoardMgr(t, br, nil)
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	var sawFetch, sawExtract bool
	for _, c := range br.cmds {
		if slices.Contains(c, "--allow-untrusted") {
			t.Errorf("must not allow untrusted: %v", c)
		}
		if slices.Contains(c, "add") && !slices.Contains(c, "--initdb") {
			t.Errorf("a board install ran apk add for packages: %v", c)
		}
		if slices.Contains(c, "fetch") {
			sawFetch = true
			if slices.Contains(c, "-R") || slices.Contains(c, "--recursive") {
				t.Errorf("fetch must not follow dependencies: %v", c)
			}
			for _, p := range PackagesFBDev {
				if !slices.Contains(c, p) {
					t.Fatalf("fetch lacks %s", p)
				}
			}
			for _, p := range []string{"llvm22-libs", "mesa-dri-gallium", "cage", "flite"} {
				if slices.Contains(c, p) {
					t.Errorf("an fbdev board fetches %s", p)
				}
			}
		}
		if slices.Contains(c, "extract") {
			sawExtract = true
		}
	}
	if !sawFetch || !sawExtract {
		t.Fatalf("fetch %v extract %v: %v", sawFetch, sawExtract, br.cmds)
	}
	db, _ := os.ReadFile(filepath.Join(m.Root(), "lib/apk/db/installed"))
	if !strings.Contains(string(db), "P:tool\nV:1.0-r0\nF:usr/bin\nR:tool\nZ:Q1") {
		t.Errorf("installed db: %q", db)
	}
	if !m.Installed() {
		t.Fatal("not marked installed")
	}
	mark, _ := os.ReadFile(filepath.Join(m.Root(), markerName))
	if strings.TrimSpace(string(mark)) != Version+"-fbdev" {
		t.Errorf("marker %q", mark)
	}
	if _, err := os.Stat(filepath.Join(m.Data, "dl", "pkgs")); err == nil {
		t.Error("the fetched packages are left behind")
	}
}

func TestBoardMarkerIsPerBoard(t *testing.T) {
	br := newBoardRun(t)
	m := newBoardMgr(t, br, nil)
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Board = BoardDRM
	if m.Installed() {
		t.Error("an fbdev runtime counts as installed for a DRM board")
	}
	m.Board = BoardFull
	if m.Installed() {
		t.Error("an fbdev runtime counts as the full one")
	}
}

func TestBoardInstallFallsBackToFull(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fail    string
		missing map[string]string
	}{
		{"missing library", "", map[string]string{"libnew.so.1": "usr/lib/chromium/chromium"}},
		{"fetch fails", "fetch", nil},
		{"extract refuses", "extract", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br := newBoardRun(t)
			br.fail = tc.fail
			m := newBoardMgr(t, br, tc.missing)
			if err := m.Install(context.Background()); err != nil {
				t.Fatal(err)
			}
			last := br.cmds[len(br.cmds)-1]
			if !slices.Contains(last, "add") || !slices.Contains(last, "chromium") || !slices.Contains(last, "--initdb") {
				t.Fatalf("no full apk add after the board install failed: %v", br.cmds)
			}
			if _, err := os.Stat(filepath.Join(m.Root(), "usr/bin/tool")); tc.fail == "" && err == nil {
				t.Error("the lean root was not wiped before the full install")
			}
			if _, err := os.Stat(filepath.Join(m.Root(), "etc/apk/keys/a.rsa.pub")); err != nil {
				t.Error("the full install's root has no keys")
			}
		})
	}
}

func TestVersionDifferenceIsOnlyLogged(t *testing.T) {
	br := newBoardRun(t)
	old := analyzedVersions["tool"]
	analyzedVersions["tool"] = "0.9-r0"
	t.Cleanup(func() {
		if old == "" {
			delete(analyzedVersions, "tool")
		} else {
			analyzedVersions["tool"] = old
		}
	})
	var logged bytes.Buffer
	m := newBoardMgr(t, br, nil)
	m.Log = slog.New(slog.NewTextHandler(&logged, nil))
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "differ from the versions") {
		t.Errorf("no warning: %s", logged.String())
	}
	for _, c := range br.cmds {
		if slices.Contains(c, "add") && slices.Contains(c, "chromium") {
			t.Error("a version difference fell back to the full install")
		}
	}
}

func TestListsLeaveOutWhatTheBoardNeverLoads(t *testing.T) {
	for _, p := range []string{"llvm22-libs", "mesa", "mesa-dri-gallium", "cage", "seatd", "wlroots0.20", "flite", "gtk4.0"} {
		if slices.Contains(PackagesFBDev, p) {
			t.Errorf("fbdev list has %s", p)
		}
	}
	for _, p := range []string{"chromium", "xorg-server", "xf86-video-fbdev", "xdotool", "font-dejavu", "patchelf"} {
		if !slices.Contains(PackagesFBDev, p) {
			t.Errorf("fbdev list lacks %s", p)
		}
	}
	for _, p := range []string{"chromium", "cage", "seatd", "wlr-randr", "mesa-dri-gallium", "mesa-egl", "wtype", "font-dejavu"} {
		if !slices.Contains(PackagesDRM, p) {
			t.Errorf("drm list lacks %s", p)
		}
	}
	for _, p := range []string{"flite", "gtk4.0", "xf86-video-fbdev"} {
		if slices.Contains(PackagesDRM, p) {
			t.Errorf("drm list has %s", p)
		}
	}
}

// The real check: a board root missing a file its session starts is not a board install, even when
// every ELF file it holds links nothing missing.
func TestMissingLibrariesRequiresTheSessionsFiles(t *testing.T) {
	root := t.TempDir()
	put := func(rel string) {
		os.MkdirAll(filepath.Join(root, filepath.Dir(rel)), 0o755)
		os.WriteFile(filepath.Join(root, rel), tinyELF(), 0o755)
	}
	for _, rel := range BoardFBDev.required() {
		put(rel)
	}
	got, err := MissingLibraries(root, BoardFBDev)
	if err != nil || len(got) != 0 {
		t.Fatalf("a complete fbdev root: %v %v", got, err)
	}
	os.Remove(filepath.Join(root, "usr/lib/xorg/modules/drivers/fbdev_drv.so"))
	got, _ = MissingLibraries(root, BoardFBDev)
	if _, ok := got["usr/lib/xorg/modules/drivers/fbdev_drv.so"]; !ok {
		t.Errorf("the fbdev driver gone, not reported: %v", got)
	}
	got, _ = MissingLibraries(root, BoardDRM)
	if _, ok := got["usr/bin/cage"]; !ok {
		t.Errorf("an fbdev root passes as a DRM one: %v", got)
	}
}

// tinyELF is the smallest file debug/elf reads as a valid aarch64 program: a 64-byte header with no
// sections, so it links nothing.
func tinyELF() []byte {
	h := make([]byte, 64)
	copy(h, "\x7fELF")
	h[4], h[5], h[6] = 2, 1, 1                  // 64-bit, little endian, version 1
	binary.LittleEndian.PutUint16(h[16:], 2)    // ET_EXEC
	binary.LittleEndian.PutUint16(h[18:], 0xb7) // EM_AARCH64
	binary.LittleEndian.PutUint32(h[20:], 1)    // EV_CURRENT
	binary.LittleEndian.PutUint16(h[52:], 64)   // header size
	binary.LittleEndian.PutUint16(h[54:], 56)   // program header size
	binary.LittleEndian.PutUint16(h[58:], 64)   // section header size
	return h
}

// A launcher that is there but cannot be started is as good as missing: a folder, a non-ELF file,
// a program without its execute bit, or an ELF file that cannot be parsed all send the install to
// the full fallback. A module (.so) needs no execute bit.
func TestMissingLibrariesRejectsUnusableLaunchers(t *testing.T) {
	complete := func() string {
		root := t.TempDir()
		for _, rel := range BoardFBDev.required() {
			os.MkdirAll(filepath.Join(root, filepath.Dir(rel)), 0o755)
			os.WriteFile(filepath.Join(root, rel), tinyELF(), 0o755)
		}
		return root
	}
	const xorg = "usr/libexec/Xorg"
	const drv = "usr/lib/xorg/modules/drivers/fbdev_drv.so"
	cases := []struct {
		name string
		rel  string
		mess func(path string)
	}{
		{"a folder", xorg, func(p string) { os.Remove(p); os.Mkdir(p, 0o755) }},
		{"not ELF", xorg, func(p string) { os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755) }},
		{"not executable", xorg, func(p string) { os.Chmod(p, 0o644) }},
		{"corrupt ELF", "usr/lib/chromium/chromium", func(p string) {
			os.WriteFile(p, append([]byte("\x7fELF"), make([]byte, 12)...), 0o755)
		}},
	}
	for _, c := range cases {
		root := complete()
		c.mess(filepath.Join(root, c.rel))
		got, err := MissingLibraries(root, BoardFBDev)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if _, ok := got[c.rel]; !ok {
			t.Errorf("%s: %s not reported: %v", c.name, c.rel, got)
		}
	}
	root := complete()
	os.Chmod(filepath.Join(root, drv), 0o644)
	if got, _ := MissingLibraries(root, BoardFBDev); len(got) != 0 {
		t.Errorf("a module without the execute bit is reported: %v", got)
	}
}

// A launcher that is a link is followed inside the runtime: an absolute target is a runtime path,
// never the host's, and a link that leaves the runtime is reported.
func TestMissingLibrariesFollowsLinksInsideTheRuntime(t *testing.T) {
	root := t.TempDir()
	for _, rel := range BoardFBDev.required() {
		os.MkdirAll(filepath.Join(root, filepath.Dir(rel)), 0o755)
		os.WriteFile(filepath.Join(root, rel), tinyELF(), 0o755)
	}
	xorg := filepath.Join(root, "usr/libexec/Xorg")
	os.Rename(xorg, xorg+".real")
	if err := os.Symlink("/usr/libexec/Xorg.real", xorg); err != nil {
		t.Fatal(err)
	}
	if got, _ := MissingLibraries(root, BoardFBDev); len(got) != 0 {
		t.Errorf("an absolute link inside the runtime is reported: %v", got)
	}
	drv := filepath.Join(root, "usr/lib/xorg/modules/drivers/fbdev_drv.so")
	os.Rename(drv, drv+".1")
	os.Chmod(drv+".1", 0o644)
	os.Symlink("fbdev_drv.so.1", drv)
	if got, _ := MissingLibraries(root, BoardFBDev); len(got) != 0 {
		t.Errorf("a module reached by a link needs no execute bit: %v", got)
	}
	os.Remove(xorg)
	os.Symlink("../../../../../../../../bin/sh", xorg)
	if got, _ := MissingLibraries(root, BoardFBDev); got["usr/libexec/Xorg"] == "" {
		t.Errorf("a link out of the runtime passes: %v", got)
	}
}

// The packages are unpacked a few at a time and each file goes once it is unpacked, so the
// downloads and the unpacked runtime never fill the add-on's folder together.
func TestBoardInstallDeletesEachPackageOnceUnpacked(t *testing.T) {
	br := &boardRun{t: t, files: map[string]map[string]string{}, pkgs: map[string][]byte{}}
	const n = 2*extractBatch + 3
	for i := range n {
		name := fmt.Sprintf("p%02d", i)
		br.files[name] = map[string]string{"usr/share/" + name: "x"}
		br.pkgs[name+"-1.0-r0.apk"] = apkFile(t, name, "1.0-r0", br.files[name])
	}
	m := newBoardMgr(t, br, nil)
	var all []string
	for name := range br.pkgs {
		all = append(all, name)
	}
	slices.Sort(all)
	unpacked := 0
	run := br.run
	m.Run = func(ctx context.Context, argv, env []string) error {
		if slices.Contains(argv, "extract") {
			left, _ := filepath.Glob(filepath.Join(m.Data, "dl", "pkgs", "*.apk"))
			for i := range left {
				left[i] = filepath.Base(left[i])
			}
			if !slices.Equal(left, all[unpacked:]) {
				t.Errorf("before a batch: package files left %v, want %v", left, all[unpacked:])
			}
			var batch []string
			for _, a := range argv {
				if strings.HasSuffix(a, ".apk") {
					batch = append(batch, filepath.Base(a))
				}
			}
			want := all[unpacked:min(unpacked+extractBatch, len(all))]
			if !slices.Equal(batch, want) {
				t.Errorf("batch %v, want %v", batch, want)
			}
			unpacked += len(batch)
		}
		return run(ctx, argv, env)
	}
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	if unpacked != n {
		t.Errorf("unpacked %d of %d", unpacked, n)
	}
}

// A board's install needs only the room its own install takes; the full one needs MinFree, and a board
// install that falls back to it checks again before downloading everything.
func TestBoardInstallFreeSpace(t *testing.T) {
	const have = 1100 << 20 // more than a DRM board needs, less than the full install
	br := newBoardRun(t)
	m := newBoardMgr(t, br, nil)
	m.Board = BoardDRM
	m.Free = func(string) (uint64, error) { return have, nil }
	if err := m.Install(context.Background()); err != nil {
		t.Fatalf("a DRM board with %d MB free: %v", have>>20, err)
	}

	br = newBoardRun(t)
	m = newBoardMgr(t, br, nil)
	m.Board = BoardFull
	m.Free = func(string) (uint64, error) { return have, nil }
	if err := m.Install(context.Background()); err == nil || !strings.Contains(err.Error(), "need about 1200 MB") {
		t.Fatalf("the full install with %d MB free: %v", have>>20, err)
	}

	br = newBoardRun(t)
	br.fail = "fetch"
	m = newBoardMgr(t, br, nil)
	m.Board = BoardDRM
	m.Free = func(string) (uint64, error) { return have, nil }
	err := m.Install(context.Background())
	if err == nil || !strings.Contains(err.Error(), "full browser runtime the drm install fell back to") {
		t.Fatalf("a fallback without the room: %v", err)
	}
	for _, c := range br.cmds {
		if slices.Contains(c, "add") && slices.Contains(c, "chromium") {
			t.Fatalf("the full install ran without the room: %v", c)
		}
	}
	if m.Installed() {
		t.Error("marked installed")
	}
}

// A reinstall the space is not there for leaves the runtime that works as it was: refused before
// anything is wiped, and when the free space cannot be read at all.
func TestRefusedReinstallKeepsTheRuntime(t *testing.T) {
	for _, tc := range []struct {
		name string
		free func(string) (uint64, error)
	}{
		{"not enough room", func(string) (uint64, error) { return 100 << 20, nil }},
		{"free space unreadable", func(string) (uint64, error) { return 0, errors.New("statfs failed") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br := newBoardRun(t)
			m := newBoardMgr(t, br, nil)
			m.Board = BoardDRM
			os.MkdirAll(filepath.Join(m.Root(), "usr/bin"), 0o755)
			os.WriteFile(filepath.Join(m.Root(), "usr/bin/kept"), []byte("old runtime"), 0o755)
			os.WriteFile(filepath.Join(m.Root(), markerName), []byte(BoardDRM.version()+"\n"), 0o644)
			m.Free = tc.free
			if err := m.Install(context.Background()); err == nil {
				t.Fatal("installed without the room")
			}
			if _, err := os.Stat(filepath.Join(m.Root(), "usr/bin/kept")); err != nil {
				t.Error("the old runtime was wiped")
			}
			if !m.Installed() {
				t.Error("the old runtime's marker went")
			}
			if len(br.cmds) != 0 {
				t.Errorf("ran %v", br.cmds)
			}
		})
	}
}

// What a runtime takes is its allocated blocks, a file with two links once.
func TestAllocatedBytesCountsAFileOnce(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a"), make([]byte, 64<<10), 0o644)
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "b")); err != nil {
		t.Skip("no hard links here:", err)
	}
	one := allocatedBytes(filepath.Join(dir, "a"))
	if one < 64<<10 {
		t.Fatalf("a 64 KiB file takes %d", one)
	}
	if got := allocatedBytes(dir, dir); got != one {
		t.Errorf("two links, the folder twice: %d, want %d", got, one)
	}
}
