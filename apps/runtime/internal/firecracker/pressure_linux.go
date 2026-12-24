package firecracker

import (
	"fmt"
	"log/slog"
	"net"
	"os"

	"golang.org/x/sys/unix"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/admission"
)

// startPressure is the I/O pressure the start budget watches: that of the runtime's own cgroup,
// which its Firecracker children share, and of containerd's, which pulls and unpacks images. When
// either cannot be read it is whole-host pressure, which covers both and everything else.
func startPressure(containerdAddress string) admission.Pressure {
	pid, err := socketOwner(containerdAddress)
	if err == nil {
		var pressure admission.Pressure
		if pressure, err = admission.CgroupPressure("/proc", "/sys/fs/cgroup", os.Getpid(), pid); err == nil {
			return pressure
		}
	}
	slog.Warn("start budget uses whole-host I/O pressure", "error", err)
	return admission.HostPressure("/proc")
}

// socketOwner returns the process listening on the Unix socket at address.
func socketOwner(address string) (int, error) {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var peer *unix.Ucred
	var peerErr error
	if err := raw.Control(func(fd uintptr) {
		peer, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if peerErr != nil {
		return 0, fmt.Errorf("read the owner of %s: %w", address, peerErr)
	}
	return int(peer.Pid), nil
}
