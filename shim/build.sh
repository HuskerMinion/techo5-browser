#!/bin/sh
# Builds the runtime's preload shims (Alpine 3.24, aarch64, musl) in an arm64 Alpine container:
# xkbdir.so (Xorg's keymap compiler path), sysvshm.so (System V shared memory for kernels without
# it), rotate.so (Xorg's quarter-turn rotation in cache-friendly tiles) and
# libasound_module_pcm_techo5.so (an ALSA output to TECHO5's add-on sound socket). Needs Docker with
# arm64 emulation. The results are committed; run this only when a .c changes.
set -eu
cd "$(dirname "$0")"
out=../internal/xkbshim
docker run --rm --platform linux/arm64 -v "$PWD:/src:ro" -v "$PWD/$out:/out" -w /src alpine:3.24 sh -euc '
	apk add --no-cache gcc musl-dev xorg-server-dev pixman-dev alsa-lib-dev >/dev/null
	for s in xkbdir sysvshm; do
		gcc -Os -fPIC -shared -Wall -Werror -Wl,-s -o /out/$s.so $s.c -lpthread
	done
	gcc -O2 -fPIC -shared -Wall -Werror -Wl,-s -I/usr/include/xorg -I/usr/include/pixman-1 -o /out/rotate.so rotate.c
	gcc -O2 -fPIC -shared -Wall -Werror -Wl,-s -o /out/libasound_module_pcm_techo5.so alsa_techo5.c -lasound -lpthread
	chown '"$(id -u):$(id -g)"' /out/xkbdir.so /out/sysvshm.so /out/rotate.so /out/libasound_module_pcm_techo5.so'
ls -l "$out"/*.so
