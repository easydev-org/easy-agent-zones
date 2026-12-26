// zone-exec: 进入 zone netns + 降权到 zone uid + Landlock 强制文件隔离 + exec
// usage: zone-exec --zone DIR --uid UID --gid GID [--netns PID] -- cmd [args...]
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <grp.h>
#include <linux/capability.h>
#ifndef PR_CAP_AMBIENT
#define PR_CAP_AMBIENT 47
#define PR_CAP_AMBIENT_RAISE 2
#endif
#include <linux/landlock.h>
#include <sched.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/syscall.h>
#include <unistd.h>

static int ll_create(const struct landlock_ruleset_attr *a, size_t s, uint32_t f) {
    return syscall(__NR_landlock_create_ruleset, a, s, f);
}
static int ll_add(int fd, int t, const struct landlock_path_beneath_attr *a, uint32_t f) {
    return syscall(__NR_landlock_add_rule, fd, t, a, f);
}
static int ll_restrict(int fd, uint32_t f) {
    return syscall(__NR_landlock_restrict_self, fd, f);
}

int main(int argc, char **argv) {
    const char *zone = NULL, *cwd = NULL;
    int uid = -1, gid = -1, netns_pid = 0;
    int i = 1;
    while (i < argc && strcmp(argv[i], "--") != 0) {
        if (strcmp(argv[i], "--zone") == 0 && i + 1 < argc) { zone = argv[i+1]; i += 2; }
        else if (strcmp(argv[i], "--cwd") == 0 && i + 1 < argc) { cwd = argv[i+1]; i += 2; }
        else if (strcmp(argv[i], "--uid") == 0 && i + 1 < argc) { uid = atoi(argv[i+1]); i += 2; }
        else if (strcmp(argv[i], "--gid") == 0 && i + 1 < argc) { gid = atoi(argv[i+1]); i += 2; }
        else if (strcmp(argv[i], "--netns") == 0 && i + 1 < argc) { netns_pid = atoi(argv[i+1]); i += 2; }
        else { fprintf(stderr, "unknown arg: %s\n", argv[i]); return 2; }
    }
    if (i < argc && strcmp(argv[i], "--") == 0) i++;
    if (!zone || i >= argc) {
        fprintf(stderr, "usage: %s --zone DIR --uid UID --gid GID [--netns PID] -- cmd...\n", argv[0]);
        return 2;
    }
    if (!cwd) cwd = zone;

    /* 1. 进入 zone netns（需要当前有权限，必须在降权之前） */
    if (netns_pid > 0) {
        char path[64];
        snprintf(path, sizeof(path), "/proc/%d/ns/net", netns_pid);
        int nfd = open(path, O_RDONLY | O_CLOEXEC);
        if (nfd < 0) { perror("open netns"); return 1; }
        if (setns(nfd, CLONE_NEWNET) < 0) { perror("setns net"); return 1; }
        close(nfd);
    }

    /* 2. 降权到 zone uid/gid，但保留 CAP_NET_BIND_SERVICE（让 zone 内服务能绑 80） */
    if (prctl(PR_SET_KEEPCAPS, 1) < 0) { perror("keepcaps"); return 1; }
    if (gid >= 0) {
        if (setgroups(0, NULL) < 0) { perror("setgroups"); return 1; }
        if (setgid(gid) < 0) { perror("setgid"); return 1; }
    }
    if (uid >= 0) {
        if (setuid(uid) < 0) { perror("setuid"); return 1; }
    }
    {
        struct __user_cap_header_struct hdr = { .version = _LINUX_CAPABILITY_VERSION_3, .pid = 0 };
        struct __user_cap_data_struct data[2] = {0};
        int cap = CAP_NET_BIND_SERVICE;
        data[cap / 32].effective |= 1u << (cap % 32);
        data[cap / 32].permitted |= 1u << (cap % 32);
        data[cap / 32].inheritable |= 1u << (cap % 32);
        if (syscall(__NR_capset, &hdr, data) < 0) { perror("capset"); return 1; }
        if (prctl(PR_CAP_AMBIENT, PR_CAP_AMBIENT_RAISE, cap, 0, 0) < 0) { perror("ambient raise"); return 1; }
    }

    /* 3. Landlock：读/执行全开，写只允许 zone 目录 */
    uint64_t handled =
        LANDLOCK_ACCESS_FS_EXECUTE | LANDLOCK_ACCESS_FS_WRITE_FILE |
        LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_READ_DIR |
        LANDLOCK_ACCESS_FS_REMOVE_DIR | LANDLOCK_ACCESS_FS_REMOVE_FILE |
        LANDLOCK_ACCESS_FS_MAKE_CHAR | LANDLOCK_ACCESS_FS_MAKE_DIR |
        LANDLOCK_ACCESS_FS_MAKE_REG | LANDLOCK_ACCESS_FS_MAKE_SOCK |
        LANDLOCK_ACCESS_FS_MAKE_FIFO | LANDLOCK_ACCESS_FS_MAKE_BLOCK |
        LANDLOCK_ACCESS_FS_MAKE_SYM | LANDLOCK_ACCESS_FS_REFER |
        LANDLOCK_ACCESS_FS_TRUNCATE;
    struct landlock_ruleset_attr attr = { .handled_access_fs = handled };
    int fd = ll_create(&attr, sizeof(attr), 0);
    if (fd < 0) { perror("landlock_create_ruleset"); return 1; }
    uint64_t read_exec = LANDLOCK_ACCESS_FS_EXECUTE | LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_READ_DIR;
    int root = open("/", O_PATH | O_CLOEXEC);
    if (root >= 0) {
        struct landlock_path_beneath_attr pa = { .allowed_access = read_exec, .parent_fd = root };
        ll_add(fd, LANDLOCK_RULE_PATH_BENEATH, &pa, 0);
        close(root);
    }
    int w = open(zone, O_PATH | O_CLOEXEC);
    if (w < 0) { perror("open zone"); return 1; }
    struct landlock_path_beneath_attr wa = { .allowed_access = handled, .parent_fd = w };
    if (ll_add(fd, LANDLOCK_RULE_PATH_BENEATH, &wa, 0) < 0) { perror("add zone"); return 1; }
    close(w);
    int dev = open("/dev", O_PATH | O_CLOEXEC);
    if (dev >= 0) {
        struct landlock_path_beneath_attr da = {
            .allowed_access = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_READ_DIR |
                              LANDLOCK_ACCESS_FS_WRITE_FILE | LANDLOCK_ACCESS_FS_EXECUTE,
            .parent_fd = dev };
        ll_add(fd, LANDLOCK_RULE_PATH_BENEATH, &da, 0);
        close(dev);
    }
    if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) < 0) { perror("no_new_privs"); return 1; }
    if (ll_restrict(fd, 0) < 0) { perror("landlock_restrict_self"); return 1; }
    close(fd);

    if (chdir(cwd) < 0) { perror("chdir"); return 1; }
    execvp(argv[i], &argv[i]);
    perror("execvp");
    return 127;
}
