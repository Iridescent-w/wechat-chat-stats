//go:build ignore

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidExporterPath(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"WeFlow-Lite.exe", "WeFlow.exe", "other.exe"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := validExporterPath(path); got != (name != "other.exe") {
			t.Fatalf("%s: unexpected validation %v", name, got)
		}
	}
	if validExporterPath("WeFlow.exe") || validExporterPath(filepath.Join(dir, "missing", "WeFlow.exe")) {
		t.Fatal("relative or missing exporter accepted")
	}
}
