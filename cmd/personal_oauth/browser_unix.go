//go:build !windows

package main

import (
	"os/exec"
	"runtime"
)

func openBrowser(uri string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	cmd := exec.Command(name, uri)
	if err := cmd.Start(); err != nil {
		return errLogin
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
