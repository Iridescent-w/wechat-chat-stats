//go:build !windows

package main

import "os/exec"

func launchBrowser(rawURL string) error {
	return exec.Command("xdg-open", rawURL).Start()
}

func browserProcesses() ([]int, error) {
	return nil, nil
}
