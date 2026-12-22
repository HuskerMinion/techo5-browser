// cagerot.so is preloaded into cage on a rotated DRM panel. The session turns cage's output with
// wlr-randr once cage is up, but when TECHO5 takes the screen for hardware video and gives it back,
// cage comes back on an output in the panel's own orientation (portrait on a Show 5 2nd gen) until
// wlr-randr turns it again: a flash of the sideways picture, and touches that miss for that moment.
// This keeps the rotation in every output commit that does not set one itself, so the output never
// shows unturned. TECHO5_CAGE_TRANSFORM is 90, 180 or 270 (wlr-randr's names); TECHO5_CAGE_OUTPUT
// is the connector (e.g. DSI-1). A commit that sets its own transform (wlr-randr) is left alone.
//
// The library takes itself out of LD_PRELOAD as it loads, so the browser cage starts does not
// inherit it.
#define _GNU_SOURCE
#define WLR_USE_UNSTABLE
#include <dlfcn.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <wlr/types/wlr_output.h>

typedef bool (*state_fn)(struct wlr_output *, const struct wlr_output_state *);

static int want = -1; // enum wl_output_transform, or -1 for off
static char want_name[64];
static int said;

__attribute__((constructor)) static void cagerot_init(void) {
	const char *t = getenv("TECHO5_CAGE_TRANSFORM");
	const char *n = getenv("TECHO5_CAGE_OUTPUT");
	if (t) {
		if (strcmp(t, "90") == 0)
			want = WL_OUTPUT_TRANSFORM_90;
		else if (strcmp(t, "180") == 0)
			want = WL_OUTPUT_TRANSFORM_180;
		else if (strcmp(t, "270") == 0)
			want = WL_OUTPUT_TRANSFORM_270;
	}
	if (n)
		snprintf(want_name, sizeof want_name, "%s", n);
	unsetenv("LD_PRELOAD");
}

static bool needs(struct wlr_output *o, const struct wlr_output_state *s) {
	if (want < 0 || !o || !s)
		return false;
	if (want_name[0] && (!o->name || strcmp(o->name, want_name) != 0))
		return false;
	if (s->committed & WLR_OUTPUT_STATE_TRANSFORM)
		return false;
	return o->transform != (enum wl_output_transform)want;
}

// call runs fn with the rotation added when the output needs it, and falls back to the commit as
// asked if the turned one is refused, so the screen never stays dark because of this.
static bool call(state_fn fn, const char *what, struct wlr_output *o, const struct wlr_output_state *s) {
	if (!fn)
		return false;
	if (!needs(o, s))
		return fn(o, s);
	struct wlr_output_state turned = *s; // wlroots copies the state the same way; nothing is freed
	turned.committed |= WLR_OUTPUT_STATE_TRANSFORM;
	turned.transform = (enum wl_output_transform)want;
	if (fn(o, &turned)) {
		if (said < 20) {
			said++;
			fprintf(stderr, "cagerot: %s keeps the rotation on %s\n", what, o->name ? o->name : "?");
		}
		return true;
	}
	return fn(o, s);
}

bool wlr_output_commit_state(struct wlr_output *o, const struct wlr_output_state *s) {
	static state_fn real;
	if (!real)
		real = (state_fn)dlsym(RTLD_NEXT, "wlr_output_commit_state");
	return call(real, "commit", o, s);
}

bool wlr_output_test_state(struct wlr_output *o, const struct wlr_output_state *s) {
	static state_fn real;
	if (!real)
		real = (state_fn)dlsym(RTLD_NEXT, "wlr_output_test_state");
	return call(real, "test", o, s);
}
