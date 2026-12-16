package main

import "testing"

func TestContainsBrowserPID(t *testing.T) {
	values := []int{101, 202, 303}
	for _, tc := range []struct {
		name string
		pid  int
		want bool
	}{
		{name: "present", pid: 202, want: true},
		{name: "absent", pid: 404, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := contains(values, tc.pid); got != tc.want {
				t.Fatalf("contains(%v, %d) = %t, want %t", values, tc.pid, got, tc.want)
			}
		})
	}
}
