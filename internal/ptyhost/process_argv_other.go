//go:build !darwin && !linux

package ptyhost

import "context"

func (*Session) IdleInteractiveShell(context.Context) bool { return false }

func processArgv(int) []string { return nil }

func processCwd(int) string { return "" }
