// vinput: Bluetooth keyboards (and the mice some of them carry) that TECHO5 lends the add-on, passed
// to cage's virtual keyboard and virtual pointer. cage finds input devices through udev, which TECHO5
// devices don't run, so it never sees the lent /dev/input/eventN nodes itself.
//
//   vinput /dev/input/event3 /dev/input/event4 ...
//
// Nodes with game pad buttons are skipped (SDL reads those). A node that goes away (released or
// disconnected) is dropped. vinput exits when stdin closes, so the add-on starts a new one with the
// new list whenever the lent devices change. Built by build.sh; run through the runtime's loader with
// WAYLAND_DISPLAY, XDG_RUNTIME_DIR and XKB_CONFIG_ROOT set.
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <linux/input.h>
#include <poll.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/mman.h>
#include <time.h>
#include <unistd.h>
#include <wayland-client.h>
#include <xkbcommon/xkbcommon.h>

#include "virtual-keyboard-unstable-v1-client-protocol.h"
#include "wlr-virtual-pointer-unstable-v1-client-protocol.h"

#define MAXDEV 16
#define NBITS(x) ((((x)-1) / (8 * sizeof(unsigned long))) + 1)
#define TESTBIT(b, a) (((a)[(b) / (8 * sizeof(unsigned long))] >> ((b) % (8 * sizeof(unsigned long)))) & 1UL)

static struct zwp_virtual_keyboard_manager_v1 *kbd_manager;
static struct zwlr_virtual_pointer_manager_v1 *ptr_manager;
static struct wl_seat *seat;

static void global(void *data, struct wl_registry *reg, uint32_t name, const char *iface, uint32_t version) {
	(void)data;
	if (strcmp(iface, zwp_virtual_keyboard_manager_v1_interface.name) == 0) {
		kbd_manager = wl_registry_bind(reg, name, &zwp_virtual_keyboard_manager_v1_interface, 1);
	} else if (strcmp(iface, zwlr_virtual_pointer_manager_v1_interface.name) == 0) {
		ptr_manager = wl_registry_bind(reg, name, &zwlr_virtual_pointer_manager_v1_interface, 1);
	} else if (strcmp(iface, wl_seat_interface.name) == 0 && seat == NULL) {
		seat = wl_registry_bind(reg, name, &wl_seat_interface, version < 7 ? version : 7);
	}
}

static void global_remove(void *data, struct wl_registry *reg, uint32_t name) {
	(void)data, (void)reg, (void)name;
}

static const struct wl_registry_listener listener = {global, global_remove};

static uint32_t now_ms(void) {
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return (uint32_t)(t.tv_sec * 1000 + t.tv_nsec / 1000000);
}

enum { KIND_NONE = 0, KIND_KEYS = 1, KIND_MOUSE = 2 };

// kind says what a node gives: keys (KEY_A and KEY_ENTER), a mouse (REL_X and BTN_LEFT), both, or
// nothing to pass on (a game pad, or anything else).
static int kind(int fd) {
	unsigned long ev[NBITS(EV_MAX + 1)] = {0}, key[NBITS(KEY_MAX + 1)] = {0}, rel[NBITS(REL_MAX + 1)] = {0};
	if (ioctl(fd, EVIOCGBIT(0, sizeof ev), ev) < 0) {
		return KIND_NONE;
	}
	if (TESTBIT(EV_KEY, ev)) {
		ioctl(fd, EVIOCGBIT(EV_KEY, sizeof key), key);
	}
	if (TESTBIT(EV_REL, ev)) {
		ioctl(fd, EVIOCGBIT(EV_REL, sizeof rel), rel);
	}
	if (TESTBIT(BTN_GAMEPAD, key) || TESTBIT(BTN_JOYSTICK, key)) {
		return KIND_NONE;
	}
	int k = KIND_NONE;
	if (TESTBIT(KEY_A, key) && TESTBIT(KEY_ENTER, key)) {
		k |= KIND_KEYS;
	}
	if (TESTBIT(REL_X, rel) && TESTBIT(BTN_LEFT, key)) {
		k |= KIND_MOUSE;
	}
	return k;
}

static struct xkb_state *xstate;
static struct zwp_virtual_keyboard_v1 *kbd;
static struct zwlr_virtual_pointer_v1 *ptr;
static uint32_t sent_mods[4];

// keyboard makes the virtual keyboard with the default (US) keymap.
static int keyboard(void) {
	struct xkb_context *ctx = xkb_context_new(XKB_CONTEXT_NO_FLAGS);
	if (ctx == NULL) {
		return -1;
	}
	struct xkb_keymap *km = xkb_keymap_new_from_names(ctx, NULL, XKB_KEYMAP_COMPILE_NO_FLAGS);
	if (km == NULL) {
		fprintf(stderr, "vinput: no keymap (XKB_CONFIG_ROOT?)\n");
		return -1;
	}
	char *s = xkb_keymap_get_as_string(km, XKB_KEYMAP_FORMAT_TEXT_V1);
	if (s == NULL) {
		return -1;
	}
	size_t n = strlen(s) + 1;
	int fd = memfd_create("vinput-keymap", MFD_CLOEXEC);
	if (fd < 0 || write(fd, s, n) != (ssize_t)n) {
		return -1;
	}
	free(s);
	xstate = xkb_state_new(km);
	kbd = zwp_virtual_keyboard_manager_v1_create_virtual_keyboard(kbd_manager, seat);
	zwp_virtual_keyboard_v1_keymap(kbd, WL_KEYBOARD_KEYMAP_FORMAT_XKB_V1, fd, (uint32_t)n);
	close(fd);
	return 0;
}

// held is each device's keys and mouse buttons down now, so that a device that goes (asleep,
// disconnected, released) or vinput ending lets go of them instead of leaving them held.
static unsigned char held[MAXDEV + 2][BTN_MISC / 8];
static unsigned char held_btn[MAXDEV + 2];

static void key(uint16_t code, int value) {
	if (kbd == NULL || value == 2) { // 2 is the kernel's auto-repeat: the client repeats
		return;
	}
	zwp_virtual_keyboard_v1_key(kbd, now_ms(), code, value ? WL_KEYBOARD_KEY_STATE_PRESSED : WL_KEYBOARD_KEY_STATE_RELEASED);
	xkb_state_update_key(xstate, code + 8, value ? XKB_KEY_DOWN : XKB_KEY_UP);
	uint32_t m[4] = {
		xkb_state_serialize_mods(xstate, XKB_STATE_MODS_DEPRESSED),
		xkb_state_serialize_mods(xstate, XKB_STATE_MODS_LATCHED),
		xkb_state_serialize_mods(xstate, XKB_STATE_MODS_LOCKED),
		xkb_state_serialize_layout(xstate, XKB_STATE_LAYOUT_EFFECTIVE),
	};
	if (memcmp(m, sent_mods, sizeof m) != 0) {
		memcpy(sent_mods, m, sizeof m);
		zwp_virtual_keyboard_v1_modifiers(kbd, m[0], m[1], m[2], m[3]);
	}
}

// mouse passes one event of a mouse node; frame says a SYN_REPORT ends a group.
static int pending;

// release lets go of what device i holds.
static void release(int i) {
	for (int c = 0; c < BTN_MISC; c++) {
		if (held[i][c / 8] & (1 << (c % 8))) {
			key((uint16_t)c, 0);
		}
	}
	memset(held[i], 0, sizeof held[i]);
	for (int b = 0; b < 8; b++) {
		if (ptr != NULL && (held_btn[i] & (1 << b))) {
			zwlr_virtual_pointer_v1_button(ptr, now_ms(), BTN_LEFT + b, WL_POINTER_BUTTON_STATE_RELEASED);
			zwlr_virtual_pointer_v1_frame(ptr);
		}
	}
	held_btn[i] = 0;
}

static void mouse(const struct input_event *e) {
	if (ptr == NULL) {
		return;
	}
	uint32_t t = now_ms();
	if (e->type == EV_REL) {
		switch (e->code) {
		case REL_X:
			zwlr_virtual_pointer_v1_motion(ptr, t, wl_fixed_from_int(e->value), 0);
			break;
		case REL_Y:
			zwlr_virtual_pointer_v1_motion(ptr, t, 0, wl_fixed_from_int(e->value));
			break;
		case REL_WHEEL:
			zwlr_virtual_pointer_v1_axis_source(ptr, WL_POINTER_AXIS_SOURCE_WHEEL);
			zwlr_virtual_pointer_v1_axis_discrete(ptr, t, WL_POINTER_AXIS_VERTICAL_SCROLL, wl_fixed_from_int(-15 * e->value), -e->value);
			break;
		case REL_HWHEEL:
			zwlr_virtual_pointer_v1_axis_source(ptr, WL_POINTER_AXIS_SOURCE_WHEEL);
			zwlr_virtual_pointer_v1_axis_discrete(ptr, t, WL_POINTER_AXIS_HORIZONTAL_SCROLL, wl_fixed_from_int(15 * e->value), e->value);
			break;
		default:
			return;
		}
		pending = 1;
	} else if (e->type == EV_KEY && e->code >= BTN_LEFT && e->code <= BTN_TASK && e->value != 2) {
		zwlr_virtual_pointer_v1_button(ptr, t, e->code, e->value ? WL_POINTER_BUTTON_STATE_PRESSED : WL_POINTER_BUTTON_STATE_RELEASED);
		pending = 1;
		return;
	} else if (e->type == EV_SYN && e->code == SYN_REPORT && pending) {
		zwlr_virtual_pointer_v1_frame(ptr);
		pending = 0;
	}
}

int main(int argc, char **argv) {
	struct pollfd pf[MAXDEV + 2];
	int kinds[MAXDEV + 2];
	int n = 0, want = KIND_NONE;
	pf[n].fd = 0, pf[n].events = POLLIN, kinds[n++] = KIND_NONE;
	for (int i = 1; i < argc && n < MAXDEV + 1; i++) {
		int fd = open(argv[i], O_RDONLY | O_NONBLOCK | O_CLOEXEC);
		if (fd < 0) {
			fprintf(stderr, "vinput: %s: %s\n", argv[i], strerror(errno));
			continue;
		}
		int k = kind(fd);
		if (k == KIND_NONE) {
			close(fd);
			continue;
		}
		pf[n].fd = fd, pf[n].events = POLLIN, kinds[n++] = k;
		want |= k;
	}
	// The add-on starts vinput with RetroArch, often before cage has made its display: wait for it
	// (10 seconds at most).
	struct wl_display *d = NULL;
	for (int i = 0; i < 100 && (d = wl_display_connect(NULL)) == NULL; i++) {
		struct timespec t = {0, 100 * 1000 * 1000};
		nanosleep(&t, NULL);
	}
	if (d == NULL) {
		fprintf(stderr, "vinput: no display\n");
		return 1;
	}
	struct wl_registry *reg = wl_display_get_registry(d);
	wl_registry_add_listener(reg, &listener, NULL);
	wl_display_roundtrip(d);
	if ((want & KIND_KEYS) && kbd_manager == NULL) {
		fprintf(stderr, "vinput: the display has no virtual keyboards\n");
	} else if ((want & KIND_KEYS) && keyboard() < 0) {
		fprintf(stderr, "vinput: the keyboard could not be set up\n");
	}
	if ((want & KIND_MOUSE) && ptr_manager != NULL) {
		ptr = zwlr_virtual_pointer_manager_v1_create_virtual_pointer(ptr_manager, seat);
	}
	if (wl_display_roundtrip(d) < 0) {
		return 1;
	}
	pf[n].fd = wl_display_get_fd(d), pf[n].events = POLLIN, kinds[n] = KIND_NONE;
	int wl = n++;
	for (;;) {
		if (wl_display_flush(d) < 0) {
			return 1;
		}
		if (poll(pf, n, -1) < 0) {
			if (errno == EINTR) {
				continue;
			}
			return 1;
		}
		if (pf[0].revents) { // stdin: closed (or anything written) ends vinput
			char b[64];
			if (read(0, b, sizeof b) <= 0) {
				break;
			}
		}
		if (pf[wl].revents & (POLLERR | POLLHUP)) {
			return 1;
		}
		if ((pf[wl].revents & POLLIN) && wl_display_dispatch(d) < 0) {
			return 1;
		}
		for (int i = 1; i < n; i++) {
			if (i == wl || pf[i].fd < 0 || !pf[i].revents) {
				continue;
			}
			struct input_event ev[64];
			ssize_t r = read(pf[i].fd, ev, sizeof ev);
			if (r < 0 && (errno == EAGAIN || errno == EINTR)) {
				continue;
			}
			if (r <= 0) { // ENODEV: released or disconnected
				release(i);
				close(pf[i].fd);
				pf[i].fd = -1;
				continue;
			}
			for (size_t j = 0; j < (size_t)r / sizeof ev[0]; j++) {
				const struct input_event *e = &ev[j];
				if (e->type == EV_KEY && e->code < BTN_MISC && (kinds[i] & KIND_KEYS)) {
					if (e->value == 1) {
						held[i][e->code / 8] |= 1 << (e->code % 8);
					} else if (e->value == 0) {
						held[i][e->code / 8] &= ~(1 << (e->code % 8));
					}
					key(e->code, e->value);
				} else if (kinds[i] & KIND_MOUSE) {
					if (e->type == EV_KEY && e->code >= BTN_LEFT && e->code <= BTN_TASK && e->value != 2) {
						unsigned char m = 1 << (e->code - BTN_LEFT);
						held_btn[i] = e->value ? held_btn[i] | m : held_btn[i] & ~m;
					}
					mouse(e);
				}
			}
		}
	}
	for (int i = 1; i < n; i++) {
		if (i != wl) {
			release(i);
		}
	}
	if (kbd != NULL) {
		zwp_virtual_keyboard_v1_destroy(kbd);
	}
	if (ptr != NULL) {
		zwlr_virtual_pointer_v1_destroy(ptr);
	}
	wl_display_roundtrip(d);
	wl_display_disconnect(d);
	return 0;
}
