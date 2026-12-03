// vinput-x: vinput for a framebuffer session (Xorg): Bluetooth keyboards (and the mice some of them
// carry) that TECHO5 lends the add-on, passed to the X server through its XTEST extension. Xorg finds
// input devices through udev, which TECHO5 devices don't run, so it never sees the lent nodes itself.
//
//   vinput-x /dev/input/event3 /dev/input/event4 ...
//
// Nodes with game pad buttons are skipped (SDL reads those). A node that goes away is dropped.
// vinput-x exits when stdin closes, so the add-on starts a new one with the new list whenever the
// lent devices change. Built by build.sh; run through the runtime's loader with DISPLAY set.
#define _GNU_SOURCE
#include <X11/Xlib.h>
#include <X11/extensions/XTest.h>
#include <errno.h>
#include <fcntl.h>
#include <linux/input.h>
#include <poll.h>
#include <stdio.h>
#include <string.h>
#include <sys/ioctl.h>
#include <time.h>
#include <unistd.h>

#define MAXDEV 16
#define NBITS(x) ((((x)-1) / (8 * sizeof(unsigned long))) + 1)
#define TESTBIT(b, a) (((a)[(b) / (8 * sizeof(unsigned long))] >> ((b) % (8 * sizeof(unsigned long)))) & 1UL)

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

// held is each device's keys and mouse buttons down now, so that a device that goes (asleep,
// disconnected, released) or vinput-x ending lets go of them: Xorg would repeat a key left down.
static unsigned char held[MAXDEV + 2][BTN_MISC / 8];
static unsigned char held_btn[MAXDEV + 2];

static void release(Display *d, int i) {
	for (int c = 0; c < BTN_MISC; c++) {
		if (held[i][c / 8] & (1 << (c % 8))) {
			XTestFakeKeyEvent(d, c + 8, False, CurrentTime);
		}
	}
	memset(held[i], 0, sizeof held[i]);
	for (int b = 0; b < 3; b++) {
		if (held_btn[i] & (1 << b)) {
			XTestFakeButtonEvent(d, b + 1, False, CurrentTime);
		}
	}
	held_btn[i] = 0;
}

// ignore keeps an X error (a key code the server has no key for) from ending vinput-x, as Xlib's
// default handler would.
static int ignore(Display *d, XErrorEvent *e) {
	(void)d, (void)e;
	return 0;
}

static void click(Display *d, unsigned b) {
	XTestFakeButtonEvent(d, b, True, CurrentTime);
	XTestFakeButtonEvent(d, b, False, CurrentTime);
}

int main(int argc, char **argv) {
	struct pollfd pf[MAXDEV + 2];
	int kinds[MAXDEV + 2];
	int n = 0;
	pf[n].fd = 0, pf[n].events = POLLIN, kinds[n++] = KIND_NONE;
	for (int i = 1; i < argc && n < MAXDEV + 1; i++) {
		int fd = open(argv[i], O_RDONLY | O_NONBLOCK | O_CLOEXEC);
		if (fd < 0) {
			fprintf(stderr, "vinput-x: %s: %s\n", argv[i], strerror(errno));
			continue;
		}
		int k = kind(fd);
		if (k == KIND_NONE) {
			close(fd);
			continue;
		}
		pf[n].fd = fd, pf[n].events = POLLIN, kinds[n++] = k;
	}
	// The add-on starts vinput-x with the browser or the games, often before Xorg is up: wait for it
	// (10 seconds at most).
	Display *d = NULL;
	for (int i = 0; i < 100 && (d = XOpenDisplay(NULL)) == NULL; i++) {
		struct timespec t = {0, 100 * 1000 * 1000};
		nanosleep(&t, NULL);
	}
	if (d == NULL) {
		fprintf(stderr, "vinput-x: no display\n");
		return 1;
	}
	XSetErrorHandler(ignore);
	int ev, er, maj, min;
	if (!XTestQueryExtension(d, &ev, &er, &maj, &min)) {
		fprintf(stderr, "vinput-x: the display has no XTEST\n");
		return 1;
	}
	pf[n].fd = ConnectionNumber(d), pf[n].events = POLLIN, kinds[n] = KIND_NONE;
	int xi = n++;
	int dx = 0, dy = 0;
	for (;;) {
		XFlush(d);
		if (poll(pf, n, -1) < 0) {
			if (errno == EINTR) {
				continue;
			}
			return 1;
		}
		if (pf[0].revents) {
			char b[64];
			if (read(0, b, sizeof b) <= 0) {
				break;
			}
		}
		if (pf[xi].revents & (POLLERR | POLLHUP)) {
			return 1;
		}
		while (XPending(d)) { // nothing is asked for; keep the queue empty
			XEvent e;
			XNextEvent(d, &e);
		}
		for (int i = 1; i < n; i++) {
			if (i == xi || pf[i].fd < 0 || !pf[i].revents) {
				continue;
			}
			struct input_event evs[64];
			ssize_t r = read(pf[i].fd, evs, sizeof evs);
			if (r < 0 && (errno == EAGAIN || errno == EINTR)) {
				continue;
			}
			if (r <= 0) { // ENODEV: released or disconnected
				release(d, i);
				close(pf[i].fd);
				pf[i].fd = -1;
				continue;
			}
			for (size_t j = 0; j < (size_t)r / sizeof evs[0]; j++) {
				const struct input_event *e = &evs[j];
				if (e->type == EV_KEY && e->code < BTN_MISC && (kinds[i] & KIND_KEYS)) {
					// 2 is the kernel's auto-repeat: the server repeats. X key codes end at 255.
					if (e->value != 2 && e->code + 8 <= 255) {
						if (e->value) {
							held[i][e->code / 8] |= 1 << (e->code % 8);
						} else {
							held[i][e->code / 8] &= ~(1 << (e->code % 8));
						}
						XTestFakeKeyEvent(d, e->code + 8, e->value ? True : False, CurrentTime);
					}
				} else if (!(kinds[i] & KIND_MOUSE)) {
					continue;
				} else if (e->type == EV_REL && e->code == REL_X) {
					dx += e->value;
				} else if (e->type == EV_REL && e->code == REL_Y) {
					dy += e->value;
				} else if (e->type == EV_REL && e->code == REL_WHEEL) {
					for (int k = 0; k < (e->value < 0 ? -e->value : e->value); k++) {
						click(d, e->value > 0 ? 4 : 5);
					}
				} else if (e->type == EV_REL && e->code == REL_HWHEEL) {
					for (int k = 0; k < (e->value < 0 ? -e->value : e->value); k++) {
						click(d, e->value > 0 ? 7 : 6);
					}
				} else if (e->type == EV_KEY && e->value != 2 &&
					   (e->code == BTN_LEFT || e->code == BTN_MIDDLE || e->code == BTN_RIGHT)) {
					unsigned b = e->code == BTN_LEFT ? 1 : e->code == BTN_MIDDLE ? 2 : 3;
					held_btn[i] = e->value ? held_btn[i] | (1 << (b - 1)) : held_btn[i] & ~(1 << (b - 1));
					XTestFakeButtonEvent(d, b, e->value ? True : False, CurrentTime);
				} else if (e->type == EV_SYN && e->code == SYN_REPORT && (dx || dy)) {
					XTestFakeRelativeMotionEvent(d, dx, dy, CurrentTime);
					dx = dy = 0;
				}
			}
		}
	}
	for (int i = 1; i < n; i++) {
		if (i != xi) {
			release(d, i);
		}
	}
	XCloseDisplay(d);
	return 0;
}
