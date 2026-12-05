package ptyhost

import (
	"bytes"
	"os"

	"github.com/a1yamino/swarx/internal/protocol"
	"golang.org/x/sys/unix"
)

// Version 1 holders without Codex detection omit the root PID from metadata.
// Match only a foreground group on a PTY owned by this holder and the PTY ID
// inherited from its launcher. This observation is for display only.
func enrichLegacyForeground(holderPID int, sessions []protocol.PTYSession) {
	candidates := make(map[string]*protocol.PTYActivity)
	for _, session := range sessions {
		if session.Status == protocol.PTYRunning && session.Activity != nil && session.Activity.ForegroundProvider == "" {
			candidates[session.ID] = session.Activity
		}
	}
	if len(candidates) == 0 {
		return
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Geteuid())
	if err != nil {
		return
	}
	terminals := make(map[int32]int32)
	for _, proc := range procs {
		if proc.Eproc.Ppid == int32(holderPID) && proc.Eproc.Tdev != -1 && proc.Eproc.Tpgid > 0 {
			terminals[proc.Eproc.Tpgid] = proc.Eproc.Tdev
		}
	}
	for _, proc := range procs {
		pid := proc.Proc.P_pid
		if tty, ok := terminals[pid]; !ok || proc.Eproc.Tdev != tty || proc.Eproc.Pgid != pid || proc.Eproc.Tpgid != pid {
			continue
		}
		argv, env := processArgsAndEnv(int(pid))
		if !isCodexProgram(argv) {
			continue
		}
		for item := range bytes.SplitSeq(env, []byte{0}) {
			if id, ok := bytes.CutPrefix(item, []byte("SWARX_PTY_SESSION_ID=")); ok {
				if activity := candidates[string(id)]; activity != nil {
					activity.ForegroundProvider = protocol.AgentCodex
				}
				break
			}
		}
	}
}
