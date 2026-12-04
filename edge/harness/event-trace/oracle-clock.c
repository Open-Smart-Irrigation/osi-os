#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/syscall.h>
#include <sys/time.h>
#include <time.h>
#include <unistd.h>

/* The pinned native SQLite unix VFS reads realtime through gettimeofday.
 * Keep kernel monotonic clocks and sleeps native, including Node timers. */
static int64_t controlled_ms(int64_t host_ms) {
    const char *path = getenv("OSI_TRACE_CLOCK_FILE");
    if (!path || !*path) return host_ms;
    int fd = open(path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) _exit(92);
    char input[128];
    ssize_t length = read(fd, input, sizeof(input) - 1);
    close(fd);
    if (length <= 0) _exit(92);
    input[length] = 0;
    long long wall;
    char trailing;
    if (sscanf(input, "%lld %c", &wall, &trailing) != 1) _exit(92);
    return wall;
}

int gettimeofday(struct timeval *tv, void *tz) {
    int result = syscall(SYS_gettimeofday, tv, tz);
    if (result != 0) return result;
    int saved_errno = errno;
    int64_t ms = controlled_ms((int64_t)tv->tv_sec * 1000 + tv->tv_usec / 1000);
    tv->tv_sec = ms / 1000;
    tv->tv_usec = ms % 1000 * 1000;
    errno = saved_errno;
    return 0;
}
