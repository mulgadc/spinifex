package migrationworker

import (
	"errors"
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// Peer is the process at the other end of a unix socket.
type Peer struct {
	UID, PID int
	// PIDFD refers to the peer's process; -1 when the kernel gives none.
	PIDFD int
}

// errNoPeer means a connection is not a unix socket the kernel can name.
var errNoPeer = errors.New("the connection has no peer credentials")

// PeerOf reads the kernel's record of who connected. The caller closes PIDFD.
func PeerOf(c net.Conn) (Peer, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return Peer{}, errNoPeer
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return Peer{}, err
	}
	p := Peer{PIDFD: -1}
	var sockErr error
	err = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err != nil {
			sockErr = err
			return
		}
		p.UID, p.PID = int(cred.Uid), int(cred.Pid)
		if pidfd, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PEERPIDFD); err == nil {
			p.PIDFD = pidfd
		}
	})
	if err != nil {
		return Peer{}, err
	}
	if sockErr != nil {
		return Peer{}, fmt.Errorf("%w: %w", errNoPeer, sockErr)
	}
	return p, nil
}

// admit lets a connection in only from a live process of this run's unit:
// its UID, a member of its cgroup, and for the control socket its main PID.
func (r *runState) admit(c net.Conn, ctl bool) error {
	r.mu.Lock()
	u, known, stopping := r.unit, r.known, r.stopping
	r.mu.Unlock()
	switch {
	case stopping:
		return errors.New("the run is stopping")
	case !known:
		return errors.New("the unit is not started")
	}
	p, err := PeerOf(c)
	if err != nil {
		return err
	}
	if p.PIDFD >= 0 {
		defer func() { _ = unix.Close(p.PIDFD) }()
	}
	switch {
	case u.UID < 0 || p.UID != u.UID:
		return fmt.Errorf("peer UID %d is not the unit's UID %d", p.UID, u.UID)
	case ctl && p.PID != u.MainPID:
		return fmt.Errorf("peer PID %d is not the unit's main PID %d", p.PID, u.MainPID)
	}
	in, err := r.l.Host.InCgroup(u.ControlGroup, p.PID)
	if err != nil {
		return fmt.Errorf("read the unit's control group: %w", err)
	}
	if !in {
		return fmt.Errorf("peer PID %d is not in the unit's control group", p.PID)
	}
	// The cgroup read named a PID; the pidfd proves it is still the process
	// that connected and not a new one that reused the number.
	if p.PIDFD < 0 {
		return errors.New("the kernel gave no pidfd for the peer")
	}
	alive, err := pidfdAlive(p.PIDFD)
	if err != nil {
		return fmt.Errorf("check the peer process: %w", err)
	}
	if !alive {
		return errors.New("the peer process has gone")
	}
	return nil
}

// pidfdAlive polls the pidfd, which turns readable when its process exits.
// Signal 0 would need the right to signal the worker's UID, which we lack.
func pidfdAlive(pidfd int) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}} //nolint:gosec // G115: a kernel file descriptor is a C int, so it fits in int32.
	for {
		n, err := unix.Poll(fds, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		return n == 0, nil
	}
}
