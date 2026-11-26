package ptyhost

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

const getTermios = unix.TIOCGETA

func processArgv(pid int) []string {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return nil
	}
	argc := int(binary.NativeEndian.Uint32(raw))
	// Darwin prefixes argv with the executable path and NUL padding, and
	// appends the environment. Stop at argc so neither can become a flag.
	_, raw, ok := bytes.Cut(raw[4:], []byte{0})
	if !ok {
		return nil
	}
	raw = bytes.TrimLeft(raw, "\x00")
	var args []string
	for len(args) < argc {
		arg, rest, ok := bytes.Cut(raw, []byte{0})
		if !ok {
			return nil
		}
		args = append(args, string(arg))
		raw = rest
	}
	return args
}
