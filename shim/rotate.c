// rotate.so is preloaded into Xorg on a framebuffer session that is rotated. Xorg's fbdev driver
// turns each frame a quarter turn in software (the shadow module's shadowUpdateRotatePacked), a
// pixel at a time down the columns of the picture, which misses the cache on every read: on a Show
// 8 1st gen, 720p video at 1280x800 took a full core and dropped a third of the frames. This takes
// the function's place (the driver looks it up by name) and turns 32-bit pixels a quarter turn in
// 16x16 tiles, so reads and writes stay in cache. Anything else (other depths, half turns) goes to
// Xorg's own.
//
// The mapping matches Xorg's: with the shadow's rotation flag at 270, framebuffer row x, column H-1-y
// takes the picture's pixel (x, y); at 90, row W-1-x, column y; W and H are the picture's (the
// rotated screen's) size. (Checked on a Show 8 1st gen, 2026-12-01: the other way round was upside
// down, and a check on the first frame passed only because it was black.) With TECHO5_ROTATE_CHECK=N,
// frames N to N+4 are drawn by Xorg's own code and compared pixel by pixel with this mapping, the
// result going to Xorg's log; pick N so the picture has content by then.
#define _GNU_SOURCE
#include <xorg-server.h>

#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

#include <scrnintstr.h>
#include <pixmapstr.h>
#include <regionstr.h>
#include <damage.h>
#include <shadow.h>

#define TILE 16

static ShadowUpdateProc xorg_rotate;
static int said, frames, check_from = -1;

static ShadowUpdateProc original(void) {
	if (!xorg_rotate)
		xorg_rotate = (ShadowUpdateProc)dlsym(RTLD_NEXT, "shadowUpdateRotatePacked");
	return xorg_rotate;
}

void shadowUpdateRotatePacked(ScreenPtr pScreen, shadowBufPtr pBuf) {
	int rot = pBuf->randr & (SHADOW_ROTATE_90 | SHADOW_ROTATE_180 | SHADOW_ROTATE_270);
	PixmapPtr pShadow = pBuf->pPixmap;
	int shaBpp = pShadow->drawable.bitsPerPixel;

	CARD32 winSize;
	uint8_t *row0 = pBuf->window(pScreen, 0, 0, SHADOW_WINDOW_WRITE, &winSize, pBuf->closure);
	uint8_t *row1 = pBuf->window(pScreen, 1, 0, SHADOW_WINDOW_WRITE, &winSize, pBuf->closure);
	ptrdiff_t fstride = (row1 - row0) / 4;
	if (shaBpp != 32 || (rot != SHADOW_ROTATE_90 && rot != SHADOW_ROTATE_270) || !row0 || fstride <= 0 ||
	    !pShadow->devPrivate.ptr || pShadow->devKind <= 0) {
		if (original())
			original()(pScreen, pBuf);
		return;
	}
	uint32_t *fb = (uint32_t *)row0;
	const uint32_t *sha = (const uint32_t *)pShadow->devPrivate.ptr;
	ptrdiff_t sstride = pShadow->devKind / 4;
	int W = pScreen->width, H = pScreen->height;
	RegionPtr damage = DamageRegion(pBuf->pDamage);
	int nbox = RegionNumRects(damage);
	BoxPtr box = RegionRects(damage);

	if (check_from < 0) {
		const char *v = getenv("TECHO5_ROTATE_CHECK");
		check_from = v ? atoi(v) : 0;
	}
	frames++;
	if (check_from > 0 && frames >= check_from && frames < check_from + 5 && original()) {
		original()(pScreen, pBuf);
		long bad = 0, all = 0;
		for (int b = 0; b < nbox; b++)
			for (int y = box[b].y1; y < box[b].y2; y++)
				for (int x = box[b].x1; x < box[b].x2; x++) {
					ptrdiff_t at = rot == SHADOW_ROTATE_270 ? (ptrdiff_t)x * fstride + (H - 1 - y)
										: (ptrdiff_t)(W - 1 - x) * fstride + y;
					all++;
					bad += fb[at] != sha[y * sstride + x];
				}
		ErrorF("techo5 rotate: frame %d: %ld of %ld pixels differ from Xorg's own rotation\n", frames, bad, all);
		return;
	}
	if (!said) {
		said = 1;
		ErrorF("techo5 rotate: tiled quarter turns (flag %d) in use\n", rot == SHADOW_ROTATE_90 ? 90 : 270);
	}
	for (int b = 0; b < nbox; b++) {
		int x1 = box[b].x1, x2 = box[b].x2, y1 = box[b].y1, y2 = box[b].y2;
		for (int ty = y1; ty < y2; ty += TILE) {
			int tye = ty + TILE < y2 ? ty + TILE : y2;
			for (int tx = x1; tx < x2; tx += TILE) {
				int txe = tx + TILE < x2 ? tx + TILE : x2;
				for (int x = tx; x < txe; x++) {
					const uint32_t *src = sha + (ptrdiff_t)ty * sstride + x;
					if (rot == SHADOW_ROTATE_270) {
						uint32_t *dst = fb + (ptrdiff_t)x * fstride + (H - 1 - ty);
						for (int y = ty; y < tye; y++, src += sstride)
							*dst-- = *src;
					} else {
						uint32_t *dst = fb + (ptrdiff_t)(W - 1 - x) * fstride + ty;
						for (int y = ty; y < tye; y++, src += sstride)
							*dst++ = *src;
					}
				}
			}
		}
	}
}
