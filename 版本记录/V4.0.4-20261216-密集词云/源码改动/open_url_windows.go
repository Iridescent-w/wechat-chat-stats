//go:build windows

package main

import (
	"golang.org/x/sys/windows"
)

func openURL(rawURL string) error {
	target, err := windows.UTF16PtrFromString(rawURL)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, nil, target, nil, nil, windows.SW_SHOWNORMAL)
}
