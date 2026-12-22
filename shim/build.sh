#!/bin/sh
# Builds the runtime's preload shims (Alpine 3.24, aarch64, musl) in an arm64 Alpine container:
# xkbdir.so (Xorg's keymap compiler path), sysvshm.so (System V shared memory for kernels without
# it), rotate.so (Xorg's quarter-turn rotation in cache-friendly tiles),
# libasound_module_pcm_techo5.so (an ALSA output to TECHO5's add-on sound socket), vinput (lent
# Bluetooth keyboards and mice passed to cage's virtual keyboard and pointer) and vinput-x (the same
# into Xorg through XTEST) and cagerot.so (keeps cage's output rotation across screen hand-backs).
# Needs Docker with arm64 emulation. The results are committed; run this
# only when a .c changes.
set -eu
cd "$(dirname "$0")"
out=../internal/xkbshim
docker run --rm --platform linux/arm64 -v "$PWD:/src:ro" -v "$PWD/$out:/out" -w /src alpine:3.24 sh -euc '
	apk add --no-cache gcc musl-dev xorg-server-dev pixman-dev alsa-lib-dev wayland-dev wlr-protocols libxkbcommon-dev libx11-dev libxtst-dev wlroots0.20-dev >/dev/null
	for s in xkbdir sysvshm; do
		gcc -Os -fPIC -shared -Wall -Werror -Wl,-s -o /out/$s.so $s.c -lpthread
	done
	gcc -O2 -fPIC -shared -Wall -Werror -Wl,-s -I/usr/include/xorg -I/usr/include/pixman-1 -o /out/rotate.so rotate.c
	gcc -O2 -fPIC -shared -Wall -Werror -Wl,-s -o /out/libasound_module_pcm_techo5.so alsa_techo5.c -lasound -lpthread
	p=/usr/share/wlr-protocols/unstable/wlr-virtual-pointer-unstable-v1.xml
	wayland-scanner client-header $p /tmp/wlr-virtual-pointer-unstable-v1-client-protocol.h
	wayland-scanner private-code $p /tmp/vp-protocol.c
	k=protocol/virtual-keyboard-unstable-v1.xml
	wayland-scanner client-header $k /tmp/virtual-keyboard-unstable-v1-client-protocol.h
	wayland-scanner private-code $k /tmp/vk-protocol.c
	gcc -Os -Wall -Werror -Wl,-s -I/tmp -o /out/vinput vinput.c /tmp/vk-protocol.c /tmp/vp-protocol.c -lwayland-client -lxkbcommon
	gcc -Os -Wall -Werror -Wl,-s -o /out/vinput-x vinput-x.c -lX11 -lXtst
	gcc -O2 -fPIC -shared -Wall -Werror -Wl,-s $(pkg-config --cflags wlroots-0.20) -o /out/cagerot.so cagerot.c -ldl
	chown '"$(id -u):$(id -g)"' /out/xkbdir.so /out/sysvshm.so /out/rotate.so /out/libasound_module_pcm_techo5.so /out/vinput /out/vinput-x /out/cagerot.so'
ls -l "$out"/*.so "$out"/vinput "$out"/vinput-x
