//go:build !darwin

package ptyhost

import "github.com/a1yamino/swarx/internal/protocol"

func enrichLegacyForeground(int, []protocol.PTYSession) {}
