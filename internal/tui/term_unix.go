//go:build unix

package tui

import (
	"os"

	"golang.org/x/sys/unix"
)

func termSize(fd int) (int, int) {
	ws, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil || ws.Col == 0 || ws.Row == 0 {
		return 120, 40
	}
	return int(ws.Col), int(ws.Row)
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	return err == nil
}

// pollReadByte waits up to timeoutMs for one byte from fd without blocking
// indefinitely so stdin readers can observe context cancellation cleanly.
func pollReadByte(fd int, timeoutMs int) (byte, bool, error) {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, timeoutMs)
	if err != nil {
		if err == unix.EINTR {
			return 0, false, nil
		}
		return 0, false, err
	}
	if n == 0 {
		return 0, false, nil
	}
	if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 && fds[0].Revents&unix.POLLIN == 0 {
		return 0, false, unix.EPIPE
	}
	var buf [1]byte
	r, err := unix.Read(fd, buf[:])
	if err != nil {
		if err == unix.EINTR || err == unix.EAGAIN {
			return 0, false, nil
		}
		return 0, false, err
	}
	if r == 0 {
		return 0, false, unix.EPIPE
	}
	return buf[0], true, nil
}

// enableRaw switches stdin to non-canonical no-echo mode for single-key
// controls and returns a restore function. Only runs when this process is in
// the terminal's foreground process group so background/timeout wrappers never
// trigger SIGTTOU stops.
func enableRaw(fd int) (func(), bool) {
	if fg, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP); err == nil && fg != unix.Getpgrp() {
		return func() {}, false
	}
	orig, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return func() {}, false
	}
	raw := *orig
	raw.Lflag &^= unix.ECHO | unix.ICANON
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &raw); err != nil {
		return func() {}, false
	}
	return func() {
		_ = unix.IoctlSetTermios(fd, unix.TCSETS, orig)
	}, true
}
