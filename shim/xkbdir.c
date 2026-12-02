// xkbdir.so is preloaded into Xorg on a framebuffer session. Xorg runs its keymap compiler from
// XkbBinDirectory, built in as /usr/bin, which is not where the runtime is; there is no flag for
// it. Xorg exports the variable, so this sets it from TECHO5_XKB_BIN before main runs, then takes
// itself out of LD_PRELOAD so xkbcomp and Xorg's other children never load it.
#include <stdlib.h>

extern char *XkbBinDirectory __attribute__((weak));

__attribute__((constructor)) static void techo5_xkb_bin(void) {
	char *dir = getenv("TECHO5_XKB_BIN");
	if (&XkbBinDirectory != NULL && dir != NULL && dir[0] != '\0')
		XkbBinDirectory = dir;
	unsetenv("LD_PRELOAD");
}
