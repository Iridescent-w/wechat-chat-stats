//go:build ignore

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

var exporterNames = []string{"WeFlow-Lite.exe", "WeFlow.exe"}

func installedExporter() string {
	for _, hive := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		for _, name := range exporterNames {
			key, err := registry.OpenKey(hive, `Software\Microsoft\Windows\CurrentVersion\App Paths\`+name, registry.QUERY_VALUE)
			if err != nil {
				continue
			}
			value, _, _ := key.GetStringValue("")
			key.Close()
			if validExporterPath(value) {
				return value
			}
		}
	}
	roots := []string{filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")}
	for _, drive := range listDrives() {
		roots = append(roots, drive+`:\`)
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		entries, _ := os.ReadDir(root)
		for _, entry := range entries {
			if !entry.IsDir() || !strings.Contains(strings.ToLower(entry.Name()), "weflow") {
				continue
			}
			base := filepath.Join(root, entry.Name())
			dirs := []string{base, filepath.Join(base, "WeFlow-Lite"), filepath.Join(base, "WeFlow")}
			for _, dir := range dirs {
				for _, name := range exporterNames {
					path := filepath.Join(dir, name)
					if validExporterPath(path) {
						return path
					}
				}
			}
		}
	}
	return ""
}

func validExporterPath(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	for _, name := range exporterNames {
		if strings.EqualFold(filepath.Base(path), name) {
			info, err := os.Stat(path)
			return err == nil && info.Mode().IsRegular()
		}
	}
	return false
}

func openInstalledExporter() error {
	path := installedExporter()
	if path == "" {
		return os.ErrNotExist
	}
	command := exec.Command(path)
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}
