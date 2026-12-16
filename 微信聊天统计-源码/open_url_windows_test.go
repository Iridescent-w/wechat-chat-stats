//go:build windows

package main

import "testing"

func TestBrowserProcessesUsesCurrentProcessSnapshot(t *testing.T) {
	pids, err := browserProcesses()
	if err != nil {
		t.Fatalf("browserProcesses() error = %v", err)
	}
	seen := make(map[int]bool, len(pids))
	for _, pid := range pids {
		if pid <= 0 {
			t.Fatalf("browserProcesses() returned invalid PID %d", pid)
		}
		if seen[pid] {
			t.Fatalf("browserProcesses() returned duplicate PID %d", pid)
		}
		seen[pid] = true
	}
}
