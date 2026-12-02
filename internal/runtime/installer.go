package runtime

import "path/filepath"

// Packages is what the browser runtime needs.
var Packages = []string{
	"chromium", "cage", "seatd", "wlr-randr", "xorg-server", "xf86-video-fbdev", "xdotool", "wtype",
	"mesa-dri-gallium", "mesa-egl", "font-dejavu", "font-noto-emoji", "patchelf",
}

// Loader is the musl loader's path under a root.
func Loader(root string) string { return filepath.Join(root, "lib", "ld-musl-"+Arch+".so.1") }

// LibPath is the library path for programs run through Loader.
func LibPath(root string) string {
	return filepath.Join(root, "lib") + ":" + filepath.Join(root, "usr", "lib")
}

// Installer says how to run apk with no chroot and no root.
type Installer interface {
	// Command returns the command line that installs pkgs into the fresh root rt, using the apk of the
	// unpacked minirootfs at bootstrap.
	Command(bootstrap, rt string, pkgs []string) []string
}

// LoaderInstaller runs the bootstrap's apk through the bootstrap's own musl loader. Verified on a
// device with apk-tools 3.0.9: apk 3 has --usermode only together with --initdb, the root is a fresh
// directory (with the bootstrap's keys copied in), and scripts are off. Signatures are checked
// against the copied keys; there is no --allow-untrusted.
type LoaderInstaller struct{}

func (LoaderInstaller) Command(bootstrap, rt string, pkgs []string) []string {
	argv := []string{
		Loader(bootstrap), "--library-path", LibPath(bootstrap),
		filepath.Join(bootstrap, "sbin", "apk"),
		"--root", rt, "--initdb", "--usermode", "--scripts=no", "--arch", Arch, "add",
	}
	return append(argv, pkgs...)
}
