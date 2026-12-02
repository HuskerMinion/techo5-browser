// sysvshm.so gives Chromium and Xorg System V shared memory on kernels built without it
// (CONFIG_SYSVIPC off: the Spot's, the Show 5s' and the Show 8 1st gen's). Without it, X's MIT-SHM
// cannot be used and every frame Chromium draws goes to Xorg through the socket (about 1.5 MB a
// frame on a Show 5), which made the compositor drop half the video frames. Segments are files in
// TECHO5_SHM_DIR, a tmpfs folder only the browser's user can open; both processes run as that
// user. Only private segments (IPC_PRIVATE) are made, which is all MIT-SHM uses.
//
// shmget creates the file at its size, named by the id; shmat maps it shared; shmctl answers
// IPC_STAT from the file (owner, mode, size) and takes IPC_RMID; shmdt unmaps. As on Linux, a
// removed segment can still be attached until its creator lets go of it: the file is deleted when
// the creating process detaches it after IPC_RMID (the launcher empties the folder at each start
// for a creator that crashed).
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ipc.h>
#include <sys/mman.h>
#include <sys/shm.h>
#include <sys/stat.h>
#include <unistd.h>

#define MAXSEG 256

struct seg {
	void *addr;
	size_t size;
	int id;
	int mine;    // created by this process
	int removed; // IPC_RMID asked by this process
};

static struct seg segs[MAXSEG];
// created holds the ids this process made, with the pid that made them: a forked child inherits the
// table but is not the creator.
static int created[MAXSEG], removed_ids[MAXSEG];
static pid_t created_by[MAXSEG];
static int ncreated, nremoved;
static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
static unsigned counter;

static int path_of(int id, char *buf, size_t n) {
	const char *dir = getenv("TECHO5_SHM_DIR");
	if (!dir || !*dir)
		return -1;
	return snprintf(buf, n, "%s/%d", dir, id) < (int)n ? 0 : -1;
}

static int is_in(const int *list, int n, int id) {
	for (int i = 0; i < n; i++)
		if (list[i] == id)
			return 1;
	return 0;
}

static int made_here(int id) {
	pid_t me = getpid();
	for (int i = 0; i < ncreated; i++)
		if (created[i] == id && created_by[i] == me)
			return 1;
	return 0;
}

// forget drops id from created and removed_ids once its file is gone, so the tables hold only live
// segments however long the session runs. Called with mu held.
static void forget(int id) {
	for (int i = 0; i < ncreated; i++) {
		if (created[i] == id) {
			ncreated--;
			created[i] = created[ncreated];
			created_by[i] = created_by[ncreated];
			i--;
		}
	}
	for (int i = 0; i < nremoved; i++) {
		if (removed_ids[i] == id)
			removed_ids[i--] = removed_ids[--nremoved];
	}
}

int shmget(key_t key, size_t size, int flags) {
	(void)flags;
	char path[512];
	if (key != IPC_PRIVATE) {
		errno = ENOSYS;
		return -1;
	}
	for (int tries = 0; tries < 64; tries++) {
		pthread_mutex_lock(&mu);
		int id = (int)(((unsigned)getpid() << 10 | (counter++ & 0x3ff)) & 0x7fffffff);
		pthread_mutex_unlock(&mu);
		if (path_of(id, path, sizeof path) < 0) {
			errno = ENOSYS;
			return -1;
		}
		int fd = open(path, O_RDWR | O_CREAT | O_EXCL | O_CLOEXEC, 0600);
		if (fd < 0) {
			if (errno == EEXIST)
				continue;
			return -1;
		}
		// Allocated now, not on first write: tmpfs is small and shared, and a full one would otherwise
		// kill Xorg or Chromium with SIGBUS mid-frame; this way the segment is refused (ENOSPC).
		int fe = ftruncate(fd, (off_t)size) < 0 ? errno : posix_fallocate(fd, 0, (off_t)size);
		if (fe != 0) {
			int e = fe;
			close(fd);
			unlink(path);
			errno = e;
			return -1;
		}
		close(fd);
		pthread_mutex_lock(&mu);
		if (ncreated < MAXSEG) {
			created_by[ncreated] = getpid();
			created[ncreated++] = id;
		}
		pthread_mutex_unlock(&mu);
		return id;
	}
	errno = ENOSPC;
	return -1;
}

void *shmat(int id, const void *addr, int flags) {
	char path[512];
	if (addr != NULL || path_of(id, path, sizeof path) < 0) {
		errno = EINVAL;
		return (void *)-1;
	}
	int ro = flags & SHM_RDONLY;
	int fd = open(path, (ro ? O_RDONLY : O_RDWR) | O_CLOEXEC);
	if (fd < 0) {
		errno = EINVAL;
		return (void *)-1;
	}
	struct stat st;
	if (fstat(fd, &st) < 0 || st.st_size <= 0) {
		close(fd);
		errno = EINVAL;
		return (void *)-1;
	}
	void *p = mmap(NULL, (size_t)st.st_size, ro ? PROT_READ : PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
	close(fd);
	if (p == MAP_FAILED)
		return (void *)-1;
	pthread_mutex_lock(&mu);
	for (int i = 0; i < MAXSEG; i++) {
		if (segs[i].addr == NULL) {
			segs[i] = (struct seg){p, (size_t)st.st_size, id, made_here(id), 0};
			break;
		}
	}
	pthread_mutex_unlock(&mu);
	return p;
}

int shmdt(const void *addr) {
	char path[512];
	pthread_mutex_lock(&mu);
	for (int i = 0; i < MAXSEG; i++) {
		if (segs[i].addr == addr && addr != NULL) {
			struct seg s = segs[i];
			segs[i].addr = NULL;
			int gone = s.mine && made_here(s.id) && is_in(removed_ids, nremoved, s.id);
			if (gone)
				forget(s.id);
			pthread_mutex_unlock(&mu);
			munmap(s.addr, s.size);
			if (gone && path_of(s.id, path, sizeof path) == 0)
				unlink(path);
			return 0;
		}
	}
	pthread_mutex_unlock(&mu);
	errno = EINVAL;
	return -1;
}

int shmctl(int id, int cmd, struct shmid_ds *buf) {
	char path[512];
	if (path_of(id, path, sizeof path) < 0) {
		errno = EINVAL;
		return -1;
	}
	struct stat st;
	switch (cmd) {
	case IPC_STAT:
		if (stat(path, &st) < 0 || !buf) {
			errno = EINVAL;
			return -1;
		}
		memset(buf, 0, sizeof *buf);
		buf->shm_perm.uid = buf->shm_perm.cuid = st.st_uid;
		buf->shm_perm.gid = buf->shm_perm.cgid = st.st_gid;
		buf->shm_perm.mode = st.st_mode & 0777;
		buf->shm_segsz = (size_t)st.st_size;
		buf->shm_nattch = 1;
		buf->shm_cpid = buf->shm_lpid = getpid();
		return 0;
	case IPC_RMID: {
		if (stat(path, &st) < 0) {
			errno = EINVAL;
			return -1;
		}
		pthread_mutex_lock(&mu);
		int attached = 0;
		for (int i = 0; i < MAXSEG; i++)
			if (segs[i].addr && segs[i].id == id && made_here(id))
				attached = 1;
		if (attached && nremoved < MAXSEG)
			removed_ids[nremoved++] = id;
		if (!attached)
			forget(id);
		pthread_mutex_unlock(&mu);
		if (!attached)
			unlink(path); // nobody here holds it: gone now
		return 0;
	}
	default:
		errno = EINVAL;
		return -1;
	}
}
