package ptyhost

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

const getTermios = unix.TIOCGETA

func processArgv(pid int) []string {
	args, _ := processArgsAndEnv(pid)
	return args
}

func processArgsAndEnv(pid int) ([]string, []byte) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return nil, nil
	}
	argc := int(binary.NativeEndian.Uint32(raw))
	// Darwin prefixes argv with the executable path and NUL padding, and
	// appends the environment. Stop at argc so neither can become a flag.
	_, raw, ok := bytes.Cut(raw[4:], []byte{0})
	if !ok {
		return nil, nil
	}
	raw = bytes.TrimLeft(raw, "\x00")
	var args []string
	for len(args) < argc {
		arg, rest, ok := bytes.Cut(raw, []byte{0})
		if !ok {
			return nil, nil
		}
		args = append(args, string(arg))
		raw = rest
	}
	return args, raw
}
