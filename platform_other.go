//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

const isWindows = false

var errWindowsOnly = errors.New("this only works on Windows")

func downloadsDir() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Downloads")
}

func openPath(p string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", p).Start()
	}
	return exec.Command("xdg-open", p).Start()
}

func openWindow(url string)      { openPath(url) }
func showError(msg string)       { fmt.Fprintln(os.Stderr, msg) }
func autostartEnabled() bool     { return false }
func setAutostart(on bool) error { return errWindowsOnly }
func requestFirewallRule() error { return errWindowsOnly }
func addFirewallRule() error     { return errWindowsOnly }
