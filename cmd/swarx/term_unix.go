//go:build darwin || linux

package main

import (
	"os"
	"os/signal"

	"golang.org/x/sys/unix"
)

type termState = unix.Termios

func isTerminal(fd uintptr) bool {
	_, err := unix.IoctlGetTermios(int(fd), termGetAttr)
	return err == nil
}

func makeRaw(fd uintptr) (*termState, error) {
	original, err := unix.IoctlGetTermios(int(fd), termGetAttr)
	if err != nil {
		return nil, err
	}
	raw := *original
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0

	if err := unix.IoctlSetTermios(int(fd), termSetAttr, &raw); err != nil {
		return nil, err
	}
	return original, nil
}

func restoreTerm(fd uintptr, state *termState) error {
	if state == nil {
		return nil
	}
	return unix.IoctlSetTermios(int(fd), termSetAttr, state)
}

func getTermSize(fd uintptr) (cols, rows int, err error) {
	size, err := unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0, err
	}
	return int(size.Col), int(size.Row), nil
}

func watchWinch(ch chan<- os.Signal) bool {
	signal.Notify(ch, unix.SIGWINCH)
	return true
}
