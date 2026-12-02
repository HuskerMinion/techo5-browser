package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type fakeSource struct{ t *testing.T }

func (f fakeSource) Rootfs(_ context.Context, dir string) (string, string, error) {
	buf := build(f.t, []ent{
		{h: tar.Header{Name: "etc/apk/keys/a.rsa.pub", Typeflag: tar.TypeReg, Mode: 0o644}, body: "key"},
	})
	p := filepath.Join(dir, "mini.tar.gz")
	return p, "mini.tar.gz", os.WriteFile(p, buf.Bytes(), 0o644)
}

func newMgr(t *testing.T, free uint64) (*Manager, *[][]string) {
	var cmds [][]string
	return &Manager{
		Data: t.TempDir(), Source: fakeSource{t}, Packages: []string{"chromium", "cage"},
		Free:   func(string) (uint64, error) { return free, nil },
		Verify: func(string) error { return nil },
		Run: func(_ context.Context, argv, _ []string) error {
			cmds = append(cmds, argv)
			return nil
		},
	}, &cmds
}

func TestInstallAndMarker(t *testing.T) {
	m, cmds := newMgr(t, 5<<30)
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !m.Installed() {
		t.Fatal("not marked installed")
	}
	if len(*cmds) != 1 {
		t.Fatalf("want one apk command, got %v", *cmds)
	}
	c := (*cmds)[0]
	for _, w := range []string{"--root", "--initdb", "--usermode", "--scripts=no", "chromium", "cage"} {
		if !slices.Contains(c, w) {
			t.Errorf("apk command lacks %s: %v", w, c)
		}
	}
	if slices.Contains(c, "--allow-untrusted") {
		t.Error("must not allow untrusted")
	}
	repos, _ := os.ReadFile(filepath.Join(m.Root(), "etc/apk/repositories"))
	if !strings.Contains(string(repos), "v3.24/main") || !strings.Contains(string(repos), "v3.24/community") {
		t.Errorf("repositories: %q", repos)
	}
	if _, err := os.Stat(filepath.Join(m.Root(), "etc/apk/keys/a.rsa.pub")); err != nil {
		t.Error("key not copied")
	}
	if _, err := os.Stat(m.bootstrap()); err == nil {
		t.Error("bootstrap should be removed")
	}
	if err := m.Ensure(context.Background()); err != nil || len(*cmds) != 1 {
		t.Fatalf("second Ensure redid the install: %v %d", err, len(*cmds))
	}
}

func TestPartialIsRedone(t *testing.T) {
	m, cmds := newMgr(t, 5<<30)
	os.MkdirAll(m.Root(), 0o755)
	os.WriteFile(filepath.Join(m.Root(), markerName), []byte(Version+"\n"), 0o644)
	os.WriteFile(filepath.Join(m.Root(), "stale"), nil, 0o644)
	os.WriteFile(filepath.Join(m.Data, partialName), nil, 0o644)
	if m.Installed() {
		t.Fatal("a partial install counts as installed")
	}
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*cmds) != 1 {
		t.Fatal("not redone")
	}
	if _, err := os.Stat(filepath.Join(m.Root(), "stale")); err == nil {
		t.Error("stale file survived the wipe")
	}
}

func TestFailureLeavesNothingMarked(t *testing.T) {
	m, _ := newMgr(t, 5<<30)
	m.Run = func(context.Context, []string, []string) error { return errors.New("boom") }
	if err := m.Ensure(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if m.Installed() {
		t.Fatal("marked installed after failure")
	}
	if _, err := os.Stat(m.Root()); err == nil {
		t.Error("partial runtime left behind")
	}
}

func TestDiskSpace(t *testing.T) {
	m, cmds := newMgr(t, 300<<20)
	err := m.Ensure(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not enough free space") || !strings.Contains(err.Error(), "300 MB") {
		t.Fatalf("got %v", err)
	}
	if len(*cmds) != 0 {
		t.Fatal("ran anyway")
	}
}

func TestLoaderInstallerCommand(t *testing.T) {
	got := LoaderInstaller{}.Command("/d/bootstrap", "/d/runtime", []string{"chromium"})
	want := []string{
		"/d/bootstrap/lib/ld-musl-aarch64.so.1", "--library-path", "/d/bootstrap/lib:/d/bootstrap/usr/lib",
		"/d/bootstrap/sbin/apk", "--root", "/d/runtime", "--initdb", "--usermode", "--scripts=no",
		"--arch", "aarch64", "add", "chromium",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestSaveChecked(t *testing.T) {
	dir := t.TempDir()
	data := []byte("minirootfs")
	h := sha256.Sum256(data)
	sum := hex.EncodeToString(h[:])
	dst := filepath.Join(dir, "r.tar.gz")
	if err := saveChecked(dst, bytes.NewReader(data), int64(len(data)), sum); err != nil {
		t.Fatal(err)
	}
	if err := saveChecked(dst, bytes.NewReader(append(data, 'x')), int64(len(data)), sum); err == nil {
		t.Error("a longer file was taken")
	}
	if err := saveChecked(dst, bytes.NewReader(data[:4]), int64(len(data)), sum); err == nil {
		t.Error("a shorter file was taken")
	}
	if err := saveChecked(dst, bytes.NewReader([]byte("minirootfZ")), int64(len(data)), sum); err == nil {
		t.Error("a changed file was taken")
	}
}

func TestHTTPSOnlyRedirects(t *testing.T) {
	r, _ := http.NewRequest("GET", "http://example.invalid/x", nil)
	if httpsOnly(r, nil) == nil {
		t.Error("a redirect to http was followed")
	}
	r, _ = http.NewRequest("GET", "https://example.invalid/x", nil)
	if httpsOnly(r, nil) != nil {
		t.Error("a redirect to https was refused")
	}
}

// An install that comes out damaged is done again from scratch, up to installAttempts times; then it
// fails, leaving no runtime marked installed.
func TestDamagedInstallIsRetried(t *testing.T) {
	m, cmds := newMgr(t, 5<<30)
	bad := 1
	m.Verify = func(string) error {
		if bad > 0 {
			bad--
			return &DamagedError{Files: []string{"usr/lib/chromium/chromium"}}
		}
		return nil
	}
	if err := m.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*cmds) != 2 || !m.Installed() {
		t.Fatalf("want two apk runs and an install, got %d runs, installed %v", len(*cmds), m.Installed())
	}

	m, cmds = newMgr(t, 5<<30)
	m.Verify = func(string) error { return &DamagedError{Files: []string{"x"}} }
	err := m.Ensure(context.Background())
	var d *DamagedError
	if !errors.As(err, &d) || len(*cmds) != installAttempts || m.Installed() {
		t.Fatalf("always damaged: err %v, %d runs, installed %v", err, len(*cmds), m.Installed())
	}
}
