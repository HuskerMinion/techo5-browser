// Package runtime installs the browser runtime (Chromium, cage, Xorg, Mesa, fonts from Alpine's signed
// packages) into the add-on's own data folder, with no root and no chroot, and keeps it relocated so
// its programs run through their own musl loader.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Version names what an install holds. Change it when the package list or the way it is built changes:
// an older marker makes the next start install again.
//
// -6: installs again so they get Alpine's current Chromium (158.0.8127.107 or later). 158.0.8127.36's
// browser process crashed or stalled when cage lost its seat, which the video tap's hardware video
// does every time it takes the screen (desk unit, 2026-12-14).
const Version = "alpine-3.24-7"

// MinFree is the free space the full install needs (a board's own install needs less: Board.minFree).
const MinFree = 1200 << 20

const (
	markerName  = ".techo5-browser-installed"
	partialName = ".installing"
)

// Manager installs into Data.
type Manager struct {
	Data      string // the add-on's data dir; the runtime is Data/runtime
	Source    Source
	Installer Installer
	Packages  []string
	Board     Board // the display path: what is installed (BoardFull: everything, the fallback)
	// Missing is MissingLibraries, or the tests' stand-in.
	Missing func(root string, b Board) (map[string]string, error)
	Run     Runner                            // default: exec
	Free    func(path string) (uint64, error) // default: statfs
	Verify  func(root string) error           // default: Verify
	Log     *slog.Logger
}

// Root is the runtime's root.
func (m *Manager) Root() string { return filepath.Join(m.Data, "runtime") }

func (m *Manager) bootstrap() string { return filepath.Join(m.Data, "bootstrap") }

// Installed reports whether a finished install of this Version is there.
func (m *Manager) Installed() bool {
	b, err := os.ReadFile(filepath.Join(m.Root(), markerName))
	if err != nil || strings.TrimSpace(string(b)) != m.Board.version() {
		return false
	}
	_, err = os.Stat(filepath.Join(m.Data, partialName))
	return os.IsNotExist(err)
}

// Ensure installs the runtime if it is not there. A partial install is wiped and redone.
func (m *Manager) Ensure(ctx context.Context) error {
	if m.Installed() {
		return nil
	}
	return m.Install(ctx)
}

// Install wipes whatever is there and installs from scratch (also the way to update on demand).
func (m *Manager) Install(ctx context.Context) error {
	log := m.Log
	if log == nil {
		log = slog.Default()
	}
	run := m.Run
	if run == nil {
		run = execRunner
	}
	free := m.Free
	if free == nil {
		free = freeBytes
	}
	inst := m.Installer
	if inst == nil {
		inst = LoaderInstaller{}
	}
	pkgs := m.Packages
	if pkgs == nil {
		pkgs = Packages
	}
	if err := os.MkdirAll(m.Data, 0o755); err != nil {
		return err
	}
	// Whatever is there is replaced, so what it holds counts as free; but it is wiped only once the
	// space is known to be there, so a refused install leaves a working runtime as it was.
	need := m.Board.minFree()
	before, err := free(m.Data)
	if err != nil {
		return fmt.Errorf("runtime: cannot read free space of %s: %w", m.Data, err)
	}
	if reclaim := allocatedBytes(m.Root(), m.bootstrap(), filepath.Join(m.Data, "dl")); before+reclaim < need {
		return fmt.Errorf("runtime: not enough free space for the browser: need about %d MB, %d MB free in %s (%d MB more once the old runtime goes)",
			need>>20, before>>20, m.Data, reclaim>>20)
	}
	if err := m.wipe(); err != nil {
		return err
	}
	avail, err := free(m.Data)
	if err != nil {
		return fmt.Errorf("runtime: cannot read free space of %s: %w", m.Data, err)
	}
	if avail < need {
		return fmt.Errorf("runtime: not enough free space for the browser: need about %d MB, %d MB free in %s",
			need>>20, avail>>20, m.Data)
	}
	log.Info("browser runtime: installing", "version", m.Board.version())
	if err := os.WriteFile(filepath.Join(m.Data, partialName), nil, 0o644); err != nil {
		return err
	}
	// A file damaged on the way to storage is installed again, from scratch: apk 3 reinstalls into
	// a user-mode root only with --initdb, a fresh one.
	for attempt := 1; ; attempt++ {
		err := m.install(ctx, run, inst, pkgs, free, log)
		if err == nil {
			break
		}
		var damaged *DamagedError
		if !errors.As(err, &damaged) || attempt == installAttempts {
			m.wipe()
			return err
		}
		log.Warn("browser runtime: installing again", "attempt", attempt+1, "err", err)
		if err := m.wipeRoot(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err // stopped part way: never marked installed
	}
	os.RemoveAll(m.bootstrap())
	os.RemoveAll(filepath.Join(m.Data, "dl"))
	if err := os.WriteFile(filepath.Join(m.Root(), markerName), []byte(m.Board.version()+"\n"), 0o644); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(m.Data, partialName)); err != nil {
		return err
	}
	log.Info("browser runtime: installed")
	return nil
}

func (m *Manager) wipe() error {
	for _, d := range []string{m.Root(), m.bootstrap(), filepath.Join(m.Data, "dl")} {
		if err := os.RemoveAll(d); err != nil {
			return err
		}
	}
	err := os.Remove(filepath.Join(m.Data, partialName))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (m *Manager) install(ctx context.Context, run Runner, inst Installer, pkgs []string, free func(string) (uint64, error), log *slog.Logger) error {
	dl := filepath.Join(m.Data, "dl")
	if err := os.MkdirAll(dl, 0o755); err != nil {
		return err
	}
	tarPath, _, err := m.Source.Rootfs(ctx, dl)
	if err != nil {
		return fmt.Errorf("runtime: fetching the bootstrap: %w", err)
	}
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	err = ExtractTarGz(f, m.bootstrap())
	f.Close()
	if err != nil {
		return fmt.Errorf("runtime: unpacking the bootstrap: %w", err)
	}
	if err := PrepareRoot(m.bootstrap(), m.Root()); err != nil {
		return err
	}
	full := true
	if bi, ok := inst.(BoardInstaller); ok && m.Board != BoardFull {
		err := m.installBoard(ctx, run, bi, m.Board.packages(), log)
		if err == nil {
			var missing map[string]string
			check := m.Missing
			if check == nil {
				check = MissingLibraries
			}
			missing, err = check(m.Root(), m.Board)
			if err == nil && len(missing) > 0 {
				for lib, by := range missing {
					err = fmt.Errorf("runtime: %d libraries the session needs are not in the %s list (%s, needed by %s)",
						len(missing), m.Board, lib, by)
					break
				}
			}
		}
		if err == nil {
			full = false
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else {
			// Lean failed (a package gone or changed in Alpine since the lists were made): the full
			// install, which follows every dependency, into a fresh root.
			log.Warn("browser runtime: the board install did not hold together; installing everything instead",
				"board", m.Board, "err", err)
			if err := m.wipeRoot(); err != nil {
				return err
			}
			if err := os.RemoveAll(filepath.Join(m.Data, "dl", "pkgs")); err != nil {
				return err // the board's packages would be counted as room the full install has
			}
			// The full install needs more room than the board's did: the bootstrap and its download,
			// already there, count toward it, as they did when Install looked.
			avail, ferr := free(m.Data)
			if ferr != nil {
				return fmt.Errorf("runtime: cannot read free space of %s: %w", m.Data, ferr)
			}
			held := allocatedBytes(m.bootstrap(), filepath.Join(m.Data, "dl"))
			if avail+held < MinFree {
				return fmt.Errorf("runtime: not enough free space for the full browser runtime the %s install fell back to: need about %d MB, %d MB free in %s (and %d MB in its bootstrap)",
					m.Board, MinFree>>20, avail>>20, m.Data, held>>20)
			}
			if err := PrepareRoot(m.bootstrap(), m.Root()); err != nil {
				return err
			}
		}
	}
	if full {
		if err := run(ctx, inst.Command(m.bootstrap(), m.Root(), pkgs), []string{"HOME=" + m.Data}); err != nil {
			return fmt.Errorf("runtime: apk add: %w", err)
		}
	}
	if err := m.verify(m.Root()); err != nil {
		return err
	}
	freed, err := Trim(m.Root())
	if err != nil {
		return fmt.Errorf("runtime: trimming: %w", err)
	}
	slog.Info("browser runtime: trimmed", "freed_mb", freed>>20)
	if _, err := Relocate(ctx, m.Root(), run); err != nil {
		return fmt.Errorf("runtime: relocating: %w", err)
	}
	return nil
}

// PrepareRoot makes the fresh root apk installs into: the bootstrap's signing keys and the
// repositories (v3.24 main and community).
func PrepareRoot(bootstrap, rt string) error {
	keys := filepath.Join(rt, "etc", "apk", "keys")
	if err := os.MkdirAll(keys, 0o755); err != nil {
		return err
	}
	ents, err := os.ReadDir(filepath.Join(bootstrap, "etc", "apk", "keys"))
	if err != nil {
		return fmt.Errorf("runtime: the bootstrap has no apk keys: %w", err)
	}
	for _, e := range ents {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".pub") {
			continue // only the keys themselves
		}
		b, err := os.ReadFile(filepath.Join(bootstrap, "etc", "apk", "keys", e.Name()))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(keys, e.Name()), b, 0o644); err != nil {
			return err
		}
	}
	repos := AlpineBase + "/main\n" + AlpineBase + "/community\n"
	return os.WriteFile(filepath.Join(rt, "etc", "apk", "repositories"), []byte(repos), 0o644)
}

func execRunner(ctx context.Context, argv, env []string) error {
	if len(argv) == 0 {
		return errors.New("empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := string(out)
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		return fmt.Errorf("%s: %w: %s", filepath.Base(argv[0]), err, strings.TrimSpace(tail))
	}
	return nil
}

func freeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// installAttempts is how often an install is tried when it comes out damaged.
const installAttempts = 3

// verify checks an install; Verify unless a test replaces it.
func (m *Manager) verify(root string) error {
	if m.Verify != nil {
		return m.Verify(root)
	}
	return Verify(root)
}

// wipeRoot removes the runtime alone, keeping the downloaded bootstrap for another try.
func (m *Manager) wipeRoot() error { return os.RemoveAll(m.Root()) }

// allocatedBytes is the space the files under dirs take on the disk (their allocated blocks, each file
// once however many links it has; 0 for what cannot be read).
func allocatedBytes(dirs ...string) uint64 {
	var n uint64
	seen := map[[2]uint64]bool{}
	for _, dir := range dirs {
		filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return nil
			}
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				id := [2]uint64{uint64(st.Dev), st.Ino}
				if seen[id] {
					return nil
				}
				seen[id] = true
				n += uint64(st.Blocks) * 512
				return nil
			}
			n += uint64(fi.Size())
			return nil
		})
	}
	return n
}
