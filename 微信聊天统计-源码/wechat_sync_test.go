package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFmtCount(t *testing.T) {
	tests := []struct {
		value int64
		want  string
	}{
		{value: 0, want: "0"},
		{value: 999, want: "999"},
		{value: 1000, want: "1,000"},
		{value: 123456, want: "123,456"},
		{value: -12345, want: "-12,345"},
	}
	for _, test := range tests {
		if got := fmtCount(test.value); got != test.want {
			t.Errorf("fmtCount(%d) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestReplaceEnvironmentUsesPrivateTemp(t *testing.T) {
	env := []string{"PATH=one", "tmp=old", "TEMP=older", "KEEP=value"}
	got := replaceEnvironment(env, map[string]string{"TMP": "private", "TEMP": "private"})
	joined := strings.Join(got, "\n")
	if strings.Count(strings.ToUpper(joined), "TMP=") != 1 ||
		strings.Count(strings.ToUpper(joined), "TEMP=") != 1 {
		t.Fatalf("temporary environment was not replaced: %q", got)
	}
	if !strings.Contains(joined, "TMP=private") ||
		!strings.Contains(joined, "TEMP=private") ||
		!strings.Contains(joined, "KEEP=value") {
		t.Fatalf("unexpected child environment: %q", got)
	}
}

func TestRemoveWeChatSyncTempDir(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, weChatSyncTempPrefix+"12345-test")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "messages.jsonl"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := removeWeChatSyncTempDir(root, target); err != nil {
		t.Fatalf("remove sync temp dir: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("sync temp directory still exists: %v", err)
	}
}

func TestRemoveWeChatSyncTempDirRejectsOutsidePath(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), weChatSyncTempPrefix+"12345-test")
	if err := removeWeChatSyncTempDir(root, outside); err == nil {
		t.Fatal("expected cleanup outside the designated root to be rejected")
	}
}
