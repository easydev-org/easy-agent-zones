package main

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// zoneExecArgs are parsed from the "__zone-exec" re-exec subcommand. The daemon
// spawns itself with this subcommand so that namespace switching, setuid, ambient
// capabilities and Landlock all happen in the final process image right before
// exec, exactly like the old C zone-exec.
type zoneExecArgs struct {
	Zone     string
	Cwd      string
	UID      int
	GID      int
	Netfd    int
	Cgroup   string
	ReadOnly bool
}

func parseZoneExecArgs(args []string) (*zoneExecArgs, []string, error) {
	z := &zoneExecArgs{UID: -1, GID: -1, Netfd: -1}
	i := 0
	for i < len(args) && args[i] != "--" {
		switch args[i] {
		case "--zone":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("missing value for --zone")
			}
			z.Zone = args[i+1]
			i += 2
		case "--cwd":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("missing value for --cwd")
			}
			z.Cwd = args[i+1]
			i += 2
		case "--uid":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("missing value for --uid")
			}
			z.UID, _ = strconv.Atoi(args[i+1])
			i += 2
		case "--gid":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("missing value for --gid")
			}
			z.GID, _ = strconv.Atoi(args[i+1])
			i += 2
		case "--cgroup":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("missing value for --cgroup")
			}
			z.Cgroup = args[i+1]
			i += 2
		case "--netfd":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("missing value for --netfd")
			}
			z.Netfd, _ = strconv.Atoi(args[i+1])
			i += 2
		case "--readonly":
			z.ReadOnly = true
			i++
		default:
			return nil, nil, fmt.Errorf("unknown arg: %s", args[i])
		}
	}
	if i < len(args) && args[i] == "--" {
		i++
	}
	if z.Zone == "" || i >= len(args) {
		return nil, nil, fmt.Errorf("usage: zone-daemon __zone-exec --zone DIR --uid UID --gid GID [--netfd FD] -- cmd...")
	}
	if z.Cwd == "" {
		z.Cwd = z.Zone
	}
	return z, args[i:], nil
}

func landlockCreate(attr *unix.LandlockRulesetAttr, size uintptr, flags uint32) (int, error) {
	r, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(attr)), size, uintptr(flags))
	if errno != 0 {
		return -1, errno
	}
	return int(r), nil
}

func landlockAddRule(fd int, ruleType uint32, attr *unix.LandlockPathBeneathAttr) error {
	_, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(fd), uintptr(ruleType), uintptr(unsafe.Pointer(attr)), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func landlockRestrict(fd int) error {
	_, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(fd), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// landlockConstants mirror <linux/landlock.h>.
const (
	llExecute    = 1 << 0
	llWriteFile  = 1 << 1
	llReadFile   = 1 << 2
	llReadDir    = 1 << 3
	llRemoveDir  = 1 << 4
	llRemoveFile = 1 << 5
	llMakeChar   = 1 << 6
	llMakeDir    = 1 << 7
	llMakeReg    = 1 << 8
	llMakeSock   = 1 << 9
	llMakeFifo   = 1 << 10
	llMakeBlock  = 1 << 11
	llMakeSym    = 1 << 12
	llRefer      = 1 << 13
	llTruncate   = 1 << 14
)

// zoneExecMain performs the actual isolation and replaces the process with cmd.
// It never returns on success.
func zoneExecMain(args []string) int {
	z, cmd, err := parseZoneExecArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "zone-exec:", err)
		return 2
	}

	// ns operations (setns, landlock, no_new_privs) are per-thread; pin this
	// goroutine so the exec happens on the same thread that switched netns.
	runtime.LockOSThread()

	// 0. Join the zone's cgroup v2 (the supervisor writes cgroup.procs on our
	// behalf; the holder is in a user namespace and cannot write cgroupfs).
	if z.Cgroup != "" {
		if err := cgAdd(z.Cgroup, os.Getpid()); err != nil {
			fmt.Fprintln(os.Stderr, "zone-exec: join cgroup:", err)
		}
	}

	// 1. Enter the zone network namespace while we still have privilege.
	if z.Netfd >= 0 {
		if err := unix.Setns(z.Netfd, unix.CLONE_NEWNET); err != nil {
			fmt.Fprintln(os.Stderr, "zone-exec: setns net:", err)
			return 1
		}
		unix.Close(z.Netfd)
	}

	// 2. Drop to the zone uid/gid but keep CAP_NET_BIND_SERVICE ambient.
	if err := unix.Prctl(unix.PR_SET_KEEPCAPS, 1, 0, 0, 0); err != nil {
		fmt.Fprintln(os.Stderr, "zone-exec: keepcaps:", err)
		return 1
	}
	if z.GID >= 0 {
		if err := unix.Setgroups(nil); err != nil {
			fmt.Fprintln(os.Stderr, "zone-exec: setgroups:", err)
			return 1
		}
		if err := unix.Setgid(z.GID); err != nil {
			fmt.Fprintln(os.Stderr, "zone-exec: setgid:", err)
			return 1
		}
	}
	if z.UID >= 0 {
		if err := unix.Setuid(z.UID); err != nil {
			fmt.Fprintln(os.Stderr, "zone-exec: setuid:", err)
			return 1
		}
	}
	{
		const capNetBindService = 10
		hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3, Pid: 0}
		data := [2]unix.CapUserData{}
		data[capNetBindService/32].Effective |= 1 << (capNetBindService % 32)
		data[capNetBindService/32].Permitted |= 1 << (capNetBindService % 32)
		data[capNetBindService/32].Inheritable |= 1 << (capNetBindService % 32)
		if err := unix.Capset(&hdr, &data[0]); err != nil {
			fmt.Fprintln(os.Stderr, "zone-exec: capset:", err)
			return 1
		}
		if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_RAISE, capNetBindService, 0, 0); err != nil {
			fmt.Fprintln(os.Stderr, "zone-exec: ambient raise:", err)
			return 1
		}
	}

	// 3. Landlock: read/execute allowed everywhere, writes only inside the zone
	// directory (and /dev).
	handled := uint64(llExecute | llWriteFile | llReadFile | llReadDir |
		llRemoveDir | llRemoveFile | llMakeChar | llMakeDir | llMakeReg |
		llMakeSock | llMakeFifo | llMakeBlock | llMakeSym | llRefer | llTruncate)
	attr := unix.LandlockRulesetAttr{Access_fs: handled}
	fd, err := landlockCreate(&attr, unsafe.Sizeof(attr), 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "zone-exec: landlock_create_ruleset:", err)
		return 1
	}
	readExec := uint64(llExecute | llReadFile | llReadDir)
	addPath := func(path string, access uint64) error {
		pfd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer unix.Close(pfd)
		pa := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(pfd)}
		return landlockAddRule(fd, unix.LANDLOCK_RULE_PATH_BENEATH, &pa)
	}
	if err := addPath("/", readExec); err != nil {
		fmt.Fprintln(os.Stderr, "zone-exec: landlock add /:", err)
		return 1
	}
	if z.ReadOnly {
		// Read-only shell: no writable path under the zone (or anywhere else)
		// is allowed. Only the standard character devices stay writable so
		// ordinary redirections to /dev/null and terminal helpers work.
		for _, dev := range []string{"/dev/null", "/dev/zero", "/dev/full", "/dev/random", "/dev/urandom", "/dev/tty", "/dev/ptmx"} {
			_ = addPath(dev, uint64(llReadFile|llWriteFile))
		}
	} else {
		if err := addPath(z.Zone, handled); err != nil {
			fmt.Fprintln(os.Stderr, "zone-exec: landlock add zone:", err)
			return 1
		}
		_ = addPath("/dev", uint64(llReadFile|llReadDir|llWriteFile|llExecute))
		// The NVIDIA driver names its worker threads by writing
		// /proc/self/task/<tid>/comm. Without write access there, CUDA
		// initialization fails with CUDA_ERROR_OPERATING_SYSTEM (304) even
		// though all /dev/nvidia* nodes are accessible. A Landlock rule on
		// /proc/self/task would bind to the zone-daemon's task directory (the
		// path is resolved before exec), so allow the proc tree instead; normal
		// proc permissions still restrict writes to the zone uid's own entries.
		_ = addPath("/proc", uint64(llReadFile|llReadDir|llWriteFile|llTruncate))
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		fmt.Fprintln(os.Stderr, "zone-exec: no_new_privs:", err)
		return 1
	}
	if err := landlockRestrict(fd); err != nil {
		fmt.Fprintln(os.Stderr, "zone-exec: landlock_restrict_self:", err)
		return 1
	}
	unix.Close(fd)
	if z.ReadOnly {
		if err := installReadOnlySeccomp(); err != nil {
			fmt.Fprintln(os.Stderr, "zone-exec: read-only seccomp:", err)
			return 1
		}
	}

	if err := unix.Chdir(z.Cwd); err != nil {
		fmt.Fprintln(os.Stderr, "zone-exec: chdir:", err)
		return 1
	}
	// Resolve the executable using PATH before replacing the process.
	path, err := lookPath(cmd[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "zone-exec:", err)
		return 127
	}
	if err := syscall.Exec(path, cmd, os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, "zone-exec: exec:", err)
		return 127
	}
	return 127
}

func lookPath(name string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	pathEnv := os.Getenv("PATH")
	if pathEnv == "" {
		pathEnv = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	for _, dir := range strings.Split(pathEnv, ":") {
		if dir == "" {
			dir = "."
		}
		p := dir + "/" + name
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: executable file not found in $PATH", name)
}

// installReadOnlySeccomp blocks syscalls that Landlock does not cover and that
// could still change state from a read-only shell: metadata chmod/chown/utime/
// xattr changes, process signalling/ptrace, io_uring, and outbound connect
// (which could otherwise ask host root services to write).
// Only x86_64 is filtered; other architectures rely on Landlock.
func installReadOnlySeccomp() error {
	if runtime.GOARCH != "amd64" {
		return nil
	}
	blocked := []uint32{
		90,  // chmod
		91,  // fchmod
		268, // fchmodat
		452, // fchmodat2
		92,  // chown
		93,  // fchown
		94,  // lchown
		260, // fchownat
		132, // utime
		235, // utimes
		261, // futimesat
		280, // utimensat
		188, // setxattr
		189, // lsetxattr
		190, // fsetxattr
		197, // removexattr
		198, // lremovexattr
		199, // fremovexattr
		62,  // kill
		101, // ptrace
		311, // process_vm_writev
		42,  // connect
		425, // io_uring_setup
	}
	n := len(blocked)
	insns := make([]unix.SockFilter, 0, n+3)
	insns = append(insns, unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0})
	for i, nr := range blocked {
		insns = append(insns, unix.SockFilter{
			Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K,
			Jt:   uint8(n - i),
			Jf:   0,
			K:    nr,
		})
	}
	// Allow all other syscalls; deny with EPERM.
	insns = append(insns, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW})
	insns = append(insns, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(syscall.EPERM)})
	prog := unix.SockFprog{Len: uint16(len(insns)), Filter: &insns[0]}
	if _, _, errno := unix.Syscall(unix.SYS_PRCTL, unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog))); errno != 0 {
		return errno
	}
	return nil
}
