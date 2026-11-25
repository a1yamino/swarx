//go:build !darwin && !linux

package main

import (
	"errors"
	"fmt"
	"os"
)

type termState struct{}

func isTerminal(uintptr) bool { return false }

func makeRaw(uintptr) (*termState, error) {
	return &termState{}, nil
}

func restoreTerm(uintptr, *termState) error { return nil }

func getTermSize(uintptr) (int, int, error) {
	return 80, 24, errors.New("terminal size unsupported on this platform")
}

func watchWinch(chan<- os.Signal) bool { return false }

func terminalLeadSource() string { return fmt.Sprintf("parent:%d", os.Getppid()) }
