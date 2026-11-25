//go:build !darwin && !linux

package ptyhost

func processArgv(int) []string { return nil }
