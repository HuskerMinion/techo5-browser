// libasound_module_pcm_techo5.so is an ALSA output that sends the browser's sound to TECHO5: raw
// interleaved S16_LE, 48000 Hz, 2 channels, at unity, written to the Unix socket TECHO5 hands the
// add-on with the screen (PanelLease.AudioSocket). TECHO5 plays it at the codec's own pace with its
// volume, ducking and quiet hours. Anything else the browser plays is converted by a plug in front
// of it (see session.ASoundRC):
//
//	pcm_type.techo5 { lib "/path/libasound_module_pcm_techo5.so" }
//	pcm.!default { type plug slave.pcm "techo5" }
//	pcm.techo5 { type techo5 socket "/run/techo5-addons/<id>/audio.sock" }
//
// The device's pace comes from the socket: what the browser writes goes into a buffer here, and a
// thread sends it with a small send buffer, so it is taken only as fast as TECHO5 plays it. ALSA's
// position is what has been sent. The delay reported adds what is queued past that (the socket and
// TECHO5's ring, delay_ms, 128 by default), which keeps video in step with the sound.
//
// When TECHO5 is not there (no socket yet, or it closed: the screen was taken back), the sound is
// dropped at real time, so playback goes on, and the socket is tried again every half second.
#define _GNU_SOURCE
#ifndef PIC
#define PIC // a loadable module: no static symbol table (snd_dlsym_start)
#endif
#include <alsa/asoundlib.h>
#include <alsa/pcm_external.h>
#include <errno.h>
#include <limits.h>
#include <poll.h>
#include <pthread.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/eventfd.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

#define RATE 48000
#define FRAME 4 // bytes: 2 channels of 16 bits
#define SNDBUF 8192

struct techo5 {
	snd_pcm_ioplug_t io;
	char path[108];
	unsigned delay_frames;
	int efd; // poll descriptor: readable when the position moved

	pthread_t thread;
	pthread_mutex_t mu;
	pthread_cond_t cond;
	int quit, running;
	int sending; // the pump is reading the ring outside the lock
	uint8_t *ring;
	snd_pcm_uframes_t ring_frames;
	snd_pcm_uframes_t boundary; // ALSA's wrap point for positions (see t5_pointer)
	uint64_t queued, sent; // frames written by the browser, frames sent (or dropped)
	unsigned partial;      // bytes of the frame being sent that are already gone
	unsigned gen;          // bumped by prepare and stop: a send in flight is not counted
	int fd;                // the socket, -1 when not connected
	struct timespec retry; // when to try connecting next
};

static double now(void) {
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return t.tv_sec + t.tv_nsec / 1e9;
}

static void notify(struct techo5 *t) {
	uint64_t one = 1;
	if (write(t->efd, &one, sizeof one) < 0) {
		// already readable: nothing to do
	}
}

static int connect_socket(const char *path) {
	int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
	if (fd < 0)
		return -1;
	int sz = SNDBUF;
	setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &sz, sizeof sz);
	struct sockaddr_un a = {.sun_family = AF_UNIX};
	memcpy(a.sun_path, path, strlen(path) + 1); // checked to fit at open
	if (connect(fd, (struct sockaddr *)&a, sizeof a) < 0) {
		close(fd);
		return -1;
	}
	return fd;
}

// pump sends the buffer to the socket while playing. Called with mu held; it lets go while sending
// or waiting.
static void *pump(void *arg) {
	struct techo5 *t = arg;
	double drop_from = 0; // when dropping at real time: the clock at sent's last step
	pthread_mutex_lock(&t->mu);
	while (!t->quit) {
		if (!t->running || t->queued == t->sent) {
			drop_from = 0;
			pthread_cond_wait(&t->cond, &t->mu);
			continue;
		}
		if (t->fd < 0) {
			struct timespec n;
			clock_gettime(CLOCK_MONOTONIC, &n);
			if (n.tv_sec > t->retry.tv_sec || (n.tv_sec == t->retry.tv_sec && n.tv_nsec >= t->retry.tv_nsec)) {
				pthread_mutex_unlock(&t->mu);
				int fd = connect_socket(t->path);
				pthread_mutex_lock(&t->mu);
				t->fd = fd;
				t->partial = 0;
				t->retry = n;
				t->retry.tv_nsec += 500000000;
				if (t->retry.tv_nsec >= 1000000000) {
					t->retry.tv_sec++;
					t->retry.tv_nsec -= 1000000000;
				}
				if (fd >= 0) {
					drop_from = 0;
					continue;
				}
			}
			// Nobody to play it: let it go at real time, a few milliseconds at a time.
			double c = now();
			if (drop_from == 0)
				drop_from = c;
			uint64_t n_frames = (uint64_t)((c - drop_from) * RATE);
			if (n_frames > 0) {
				uint64_t left = t->queued - t->sent;
				if (n_frames > left)
					n_frames = left;
				t->sent += n_frames;
				drop_from += (double)n_frames / RATE;
				notify(t);
			}
			pthread_mutex_unlock(&t->mu);
			usleep(5000);
			pthread_mutex_lock(&t->mu);
			continue;
		}
		drop_from = 0;
		// Send the run of frames up to the end of the ring (or of what is queued).
		snd_pcm_uframes_t at = t->sent % t->ring_frames;
		uint64_t left = t->queued - t->sent;
		snd_pcm_uframes_t run = t->ring_frames - at;
		if (run > left)
			run = left;
		const uint8_t *p = t->ring + (size_t)at * FRAME + t->partial;
		size_t bytes = (size_t)run * FRAME - t->partial;
		int fd = t->fd;
		unsigned gen = t->gen;
		t->sending = 1;
		pthread_mutex_unlock(&t->mu);
		struct pollfd pfd = {.fd = fd, .events = POLLOUT};
		ssize_t w = 0;
		int pr = poll(&pfd, 1, 50);
		if (pr > 0)
			w = send(fd, p, bytes, MSG_NOSIGNAL | MSG_DONTWAIT);
		pthread_mutex_lock(&t->mu);
		t->sending = 0;
		pthread_cond_broadcast(&t->cond);
		if (pr > 0 && (w < 0 && errno != EAGAIN && errno != EINTR)) {
			close(t->fd);
			t->fd = -1;
			t->partial = 0;
			continue;
		}
		if (pr > 0 && (pfd.revents & (POLLHUP | POLLERR)) && w <= 0) {
			close(t->fd);
			t->fd = -1;
			t->partial = 0;
			continue;
		}
		if (w > 0 && gen == t->gen) {
			size_t done = t->partial + (size_t)w;
			t->sent += done / FRAME;
			t->partial = done % FRAME;
			notify(t);
		}
	}
	pthread_mutex_unlock(&t->mu);
	return NULL;
}

static int t5_start(snd_pcm_ioplug_t *io) {
	struct techo5 *t = io->private_data;
	pthread_mutex_lock(&t->mu);
	t->running = 1;
	pthread_cond_broadcast(&t->cond);
	pthread_mutex_unlock(&t->mu);
	return 0;
}

static int t5_stop(snd_pcm_ioplug_t *io) {
	struct techo5 *t = io->private_data;
	pthread_mutex_lock(&t->mu);
	t->running = 0;
	t->gen++;
	pthread_mutex_unlock(&t->mu);
	return 0;
}

static int t5_prepare(snd_pcm_ioplug_t *io) {
	struct techo5 *t = io->private_data;
	pthread_mutex_lock(&t->mu);
	t->running = 0;
	t->gen++;
	while (t->sending) // the ring may be replaced below
		pthread_cond_wait(&t->cond, &t->mu);
	t->queued = t->sent = 0;
	// A frame cut in half would shift every sample after it: start the stream on a new connection.
	if (t->partial && t->fd >= 0) {
		close(t->fd);
		t->fd = -1;
		t->retry.tv_sec = 0;
	}
	t->partial = 0;
	// The same wrap point ALSA computes (pcm_params.c): the largest buffer_size * 2^n that fits.
	t->boundary = io->buffer_size;
	while (t->boundary * 2 <= LONG_MAX - io->buffer_size)
		t->boundary *= 2;
	if (t->ring_frames != io->buffer_size) {
		free(t->ring);
		t->ring_frames = io->buffer_size;
		t->ring = calloc(t->ring_frames, FRAME);
	}
	int ok = t->ring != NULL;
	pthread_mutex_unlock(&t->mu);
	uint64_t drain;
	if (read(t->efd, &drain, sizeof drain) < 0) {
		// nothing pending
	}
	return ok ? 0 : -ENOMEM;
}

static snd_pcm_sframes_t t5_pointer(snd_pcm_ioplug_t *io) {
	struct techo5 *t = io->private_data;
	pthread_mutex_lock(&t->mu);
	// The position wraps at the boundary, not the buffer (SND_PCM_IOPLUG_FLAG_BOUNDARY_WA): a whole
	// buffer sent between two calls would otherwise look like no progress, and playback would stall.
	snd_pcm_sframes_t p = t->boundary ? (snd_pcm_sframes_t)(t->sent % t->boundary) : 0;
	pthread_mutex_unlock(&t->mu);
	return p;
}

static snd_pcm_sframes_t t5_transfer(snd_pcm_ioplug_t *io, const snd_pcm_channel_area_t *areas,
                                     snd_pcm_uframes_t offset, snd_pcm_uframes_t size) {
	struct techo5 *t = io->private_data;
	const uint8_t *src = (const uint8_t *)areas[0].addr + (areas[0].first + areas[0].step * offset) / 8;
	pthread_mutex_lock(&t->mu);
	uint64_t room = t->ring_frames - (t->queued - t->sent);
	if (size > room)
		size = room;
	snd_pcm_uframes_t done = 0;
	while (done < size) {
		snd_pcm_uframes_t at = t->queued % t->ring_frames;
		snd_pcm_uframes_t n = t->ring_frames - at;
		if (n > size - done)
			n = size - done;
		memcpy(t->ring + (size_t)at * FRAME, src + (size_t)done * FRAME, (size_t)n * FRAME);
		t->queued += n;
		done += n;
	}
	pthread_cond_broadcast(&t->cond);
	pthread_mutex_unlock(&t->mu);
	return (snd_pcm_sframes_t)size;
}

static int t5_delay(snd_pcm_ioplug_t *io, snd_pcm_sframes_t *delayp) {
	struct techo5 *t = io->private_data;
	pthread_mutex_lock(&t->mu);
	*delayp = (snd_pcm_sframes_t)(t->queued - t->sent) + (t->fd >= 0 ? t->delay_frames : 0);
	pthread_mutex_unlock(&t->mu);
	return 0;
}

static int t5_drain(snd_pcm_ioplug_t *io) {
	struct techo5 *t = io->private_data;
	// Wait for the buffer to go out, then for TECHO5 to play what it holds.
	for (;;) {
		pthread_mutex_lock(&t->mu);
		int empty = t->queued == t->sent || !t->running;
		int connected = t->fd >= 0;
		pthread_mutex_unlock(&t->mu);
		if (empty) {
			if (connected)
				usleep(t->delay_frames * 1000000ull / RATE);
			return 0;
		}
		usleep(5000);
	}
}

static int t5_poll_revents(snd_pcm_ioplug_t *io, struct pollfd *pfd, unsigned int nfds, unsigned short *revents) {
	struct techo5 *t = io->private_data;
	(void)nfds;
	if (pfd[0].revents & POLLIN) {
		uint64_t n;
		if (read(t->efd, &n, sizeof n) < 0) {
			// raced with another reader
		}
	}
	pthread_mutex_lock(&t->mu);
	uint64_t room = t->ring_frames - (t->queued - t->sent);
	pthread_mutex_unlock(&t->mu);
	*revents = room >= io->period_size ? POLLOUT : 0;
	return 0;
}

static int t5_close(snd_pcm_ioplug_t *io) {
	struct techo5 *t = io->private_data;
	pthread_mutex_lock(&t->mu);
	t->quit = 1;
	pthread_cond_broadcast(&t->cond);
	pthread_mutex_unlock(&t->mu);
	pthread_join(t->thread, NULL);
	if (t->fd >= 0)
		close(t->fd);
	close(t->efd);
	free(t->ring);
	pthread_mutex_destroy(&t->mu);
	pthread_cond_destroy(&t->cond);
	free(t);
	return 0;
}

static const snd_pcm_ioplug_callback_t callbacks = {
	.start = t5_start,
	.stop = t5_stop,
	.prepare = t5_prepare,
	.pointer = t5_pointer,
	.transfer = t5_transfer,
	.delay = t5_delay,
	.drain = t5_drain,
	.poll_revents = t5_poll_revents,
	.close = t5_close,
};

static int constraints(snd_pcm_ioplug_t *io) {
	static const unsigned access[] = {SND_PCM_ACCESS_RW_INTERLEAVED, SND_PCM_ACCESS_MMAP_INTERLEAVED};
	static const unsigned formats[] = {SND_PCM_FORMAT_S16_LE};
	int err;
	if ((err = snd_pcm_ioplug_set_param_list(io, SND_PCM_IOPLUG_HW_ACCESS, 2, access)) < 0 ||
	    (err = snd_pcm_ioplug_set_param_list(io, SND_PCM_IOPLUG_HW_FORMAT, 1, formats)) < 0 ||
	    (err = snd_pcm_ioplug_set_param_minmax(io, SND_PCM_IOPLUG_HW_CHANNELS, 2, 2)) < 0 ||
	    (err = snd_pcm_ioplug_set_param_minmax(io, SND_PCM_IOPLUG_HW_RATE, RATE, RATE)) < 0 ||
	    (err = snd_pcm_ioplug_set_param_minmax(io, SND_PCM_IOPLUG_HW_PERIOD_BYTES, 64 * FRAME, 64 * 1024)) < 0 ||
	    (err = snd_pcm_ioplug_set_param_minmax(io, SND_PCM_IOPLUG_HW_BUFFER_BYTES, 256 * FRAME, 1024 * 1024)) < 0 ||
	    (err = snd_pcm_ioplug_set_param_minmax(io, SND_PCM_IOPLUG_HW_PERIODS, 2, 1024)) < 0)
		return err;
	return 0;
}

SND_PCM_PLUGIN_DEFINE_FUNC(techo5) {
	snd_config_iterator_t i, next;
	const char *path = NULL;
	long delay_ms = 128;
	(void)root;
	snd_config_for_each(i, next, conf) {
		snd_config_t *n = snd_config_iterator_entry(i);
		const char *id;
		if (snd_config_get_id(n, &id) < 0)
			continue;
		if (!strcmp(id, "comment") || !strcmp(id, "type") || !strcmp(id, "hint"))
			continue;
		if (!strcmp(id, "socket")) {
			if (snd_config_get_string(n, &path) < 0)
				return -EINVAL;
			continue;
		}
		if (!strcmp(id, "delay_ms")) {
			if (snd_config_get_integer(n, &delay_ms) < 0 || delay_ms < 0 || delay_ms > 2000)
				return -EINVAL;
			continue;
		}
		SNDERR("techo5: unknown field %s", id);
		return -EINVAL;
	}
	if (!path || !*path || strlen(path) >= sizeof(((struct sockaddr_un *)0)->sun_path)) {
		SNDERR("techo5: needs a socket path");
		return -EINVAL;
	}
	if (stream != SND_PCM_STREAM_PLAYBACK)
		return -EINVAL;

	struct techo5 *t = calloc(1, sizeof *t);
	if (!t)
		return -ENOMEM;
	strcpy(t->path, path);
	t->delay_frames = (unsigned)(delay_ms * RATE / 1000);
	t->fd = -1;
	t->efd = eventfd(0, EFD_NONBLOCK | EFD_CLOEXEC);
	if (t->efd < 0) {
		free(t);
		return -errno;
	}
	pthread_mutex_init(&t->mu, NULL);
	pthread_cond_init(&t->cond, NULL);
	if (pthread_create(&t->thread, NULL, pump, t) != 0) {
		close(t->efd);
		free(t);
		return -EAGAIN;
	}

	t->io.version = SND_PCM_IOPLUG_VERSION;
	t->io.name = "TECHO5 sound";
	t->io.callback = &callbacks;
	t->io.private_data = t;
	t->io.poll_fd = t->efd;
	t->io.poll_events = POLLIN;
	// alsa-lib's rate converter (in the plug in front) writes to its slave by mmap only, so mmap access
	// is offered too: ALSA keeps that buffer and hands it to transfer. (mmap_rw would instead leave plain
	// writes in ALSA's buffer for the plugin to fetch, and transfer would never see them.)
	t->io.mmap_rw = 0;
	t->io.flags = SND_PCM_IOPLUG_FLAG_BOUNDARY_WA;
	int err = snd_pcm_ioplug_create(&t->io, name, stream, mode);
	if (err < 0) {
		t5_close(&t->io);
		return err;
	}
	if ((err = constraints(&t->io)) < 0) {
		snd_pcm_ioplug_delete(&t->io);
		return err;
	}
	*pcmp = t->io.pcm;
	return 0;
}

SND_PCM_PLUGIN_SYMBOL(techo5);
