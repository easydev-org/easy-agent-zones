package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// createNetns creates a fresh network namespace without leaving a keeper process
// behind. A tiny helper process (this binary with the __mknetns argument) is
// started with CLONE_NEWNET, sends the netns fd back over a socketpair and
// exits. The fd is then held by the holder process; as long as it is open the
// namespace stays alive.
func createNetns() (*os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("socketpair: %w", err)
	}
	parent := os.NewFile(uintptr(fds[0]), "netns-parent")
	child := os.NewFile(uintptr(fds[1]), "netns-child")
	defer parent.Close()
	defer child.Close()

	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "__mknetns")
	cmd.ExtraFiles = []*os.File{child} // becomes fd 3 in child
	cmd.Stdout = nil
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWNET,
		Pdeathsig:  syscall.SIGKILL,
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start __mknetns: %w", err)
	}
	// child no longer needed in parent
	child.Close()

	buf := make([]byte, 16)
	oob := make([]byte, unix.CmsgSpace(4))
	_, oobn, _, _, err := unix.Recvmsg(int(parent.Fd()), buf, oob, unix.MSG_CMSG_CLOEXEC)
	if err != nil {
		_ = cmd.Wait()
		return nil, fmt.Errorf("recvmsg netns fd: %w", err)
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) == 0 {
		_ = cmd.Wait()
		return nil, fmt.Errorf("parse netns fd control message: %v", err)
	}
	rights, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(rights) == 0 {
		_ = cmd.Wait()
		return nil, fmt.Errorf("parse netns fd rights: %v", err)
	}
	_ = cmd.Wait()
	f := os.NewFile(uintptr(rights[0]), "netns")
	// Bring up loopback inside the new namespace so 127.0.0.1 works for the
	// zone (independent per-zone loopback).
	if h, err := handleFor(int(f.Fd())); err == nil {
		if lo, err := h.LinkByName("lo"); err == nil {
			_ = h.LinkSetUp(lo)
		}
		h.Close()
	}
	return f, nil
}

// __mknetns is the helper process body: it runs in the new netns, sends its
// /proc/self/ns/net fd to the holder via fd 3 and exits.
func mknetnsHelper() {
	nfd, err := unix.Open("/proc/self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open netns:", err)
		os.Exit(1)
	}
	if err := unix.Sendmsg(3, []byte{0}, unix.UnixRights(nfd), nil, 0); err != nil {
		fmt.Fprintln(os.Stderr, "send netns fd:", err)
		os.Exit(1)
	}
	unix.Close(nfd)
	os.Exit(0)
}

// handleFor returns a netlink handle bound to the netns referred to by fd.
func handleFor(fd int) (*netlink.Handle, error) {
	// Only open the route netlink family: other families (e.g. sock_diag,
	// rdma) are not available inside a bare userns/netns and make
	// NewHandleAt fail with "protocol not supported".
	return netlink.NewHandleAt(netns.NsHandle(fd), unix.NETLINK_ROUTE)
}

// netnsFdPath returns /proc/self/fd/N (only useful inside this process).
func netnsFdPath(fd int) string {
	return fmt.Sprintf("/proc/self/fd/%d", fd)
}
