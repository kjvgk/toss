package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	isWindows = true
	runKey    = `Software\Microsoft\Windows\CurrentVersion\Run`
)

func downloadsDir() string {
	if p, err := windows.KnownFolderPath(windows.FOLDERID_Downloads, 0); err == nil {
		return p
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Downloads")
}

func shell(verb, file, args string) error {
	v, _ := windows.UTF16PtrFromString(verb)
	f, err := windows.UTF16PtrFromString(file)
	if err != nil {
		return err
	}
	a, _ := windows.UTF16PtrFromString(args)
	return windows.ShellExecute(0, v, f, a, nil, windows.SW_SHOWNORMAL)
}

func openPath(p string) error { return shell("open", p, "") }

// openWindow uses Edge's app mode, which looks like a normal app window,
// and falls back to the default browser.
func openWindow(url string) {
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles"} {
		edge := filepath.Join(os.Getenv(env), `Microsoft\Edge\Application\msedge.exe`)
		if _, err := os.Stat(edge); err == nil && exec.Command(edge, "--app="+url).Start() == nil {
			return
		}
	}
	openPath(url)
}

func showError(msg string) {
	m, _ := windows.UTF16PtrFromString(msg)
	t, _ := windows.UTF16PtrFromString("Toss")
	windows.MessageBox(0, m, t, windows.MB_ICONERROR)
}

func autostartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue("Toss")
	return err == nil
}

func setAutostart(on bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		if err := k.DeleteValue("Toss"); err != registry.ErrNotExist {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return k.SetStringValue("Toss", `"`+exe+`" --background`)
}

// requestFirewallRule relaunches Toss as administrator, so Windows asks first.
func requestFirewallRule() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return shell("runas", exe, "--firewall")
}

// addFirewallRule replaces any rule for this exe (a dismissed prompt leaves a
// blocking one) with one that admits only the local network.
func addFirewallRule() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	netsh := func(args ...string) error {
		c := exec.Command(filepath.Join(os.Getenv("SystemRoot"), `System32\netsh.exe`), append([]string{"advfirewall", "firewall"}, args...)...)
		c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		return c.Run()
	}
	netsh("delete", "rule", "name=all", "dir=in", "program="+exe)
	return netsh("add", "rule", "name=Toss", "dir=in", "action=allow", "program="+exe, "protocol=TCP", "remoteip=localsubnet", "profile=any")
}
