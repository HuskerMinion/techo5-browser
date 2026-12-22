// Package xkbshim holds xkbdir.so, which points a framebuffer session's Xorg at the runtime's keymap
// compiler (see shim/xkbdir.c and shim/build.sh).
package xkbshim

import _ "embed"

// SO is the shim, built for the runtime: aarch64, musl.
//
//go:embed xkbdir.so
var SO string

// SysVShm is sysvshm.so: System V shared memory over files in TECHO5_SHM_DIR, for kernels built
// without it, so X's MIT-SHM works between Chromium and Xorg (see shim/sysvshm.c).
//
//go:embed sysvshm.so
var SysVShm string

// Rotate is rotate.so: Xorg's quarter-turn shadow rotation done in cache-friendly tiles, for a
// rotated framebuffer session (see shim/rotate.c).
//
//go:embed rotate.so
var Rotate string

// ALSAPlugin is libasound_module_pcm_techo5.so: an ALSA output that sends the browser's sound to
// TECHO5's add-on sound socket (see shim/alsa_techo5.c).
//
//go:embed libasound_module_pcm_techo5.so
var ALSAPlugin string

// VInput is vinput: lent Bluetooth keyboards and mice passed to cage's virtual keyboard and pointer
// (see shim/vinput.c). It is run through the runtime's loader.
//
//go:embed vinput
var VInput string

// VInputX is vinput-x: lent Bluetooth keyboards and mice passed to Xorg through XTEST, for a
// framebuffer session (see shim/vinput-x.c). It is run through the runtime's loader.
//
//go:embed vinput-x
var VInputX string

// CageRot is cagerot.so, preloaded into cage on a rotated DRM panel: it keeps the output's rotation
// in every commit, so the picture stays turned when TECHO5 gives the screen back after hardware
// video (see shim/cagerot.c).
//
//go:embed cagerot.so
var CageRot string
