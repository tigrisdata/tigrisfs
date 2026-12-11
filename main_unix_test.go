//go:build !windows

package main

import (
	"os"
	"syscall"
	"testing"
)

func TestChangeProcessID(t *testing.T) {
	for _, tc := range []struct {
		name            string
		real, effective int
		wantCall        bool
	}{
		{"already using target", 42, 42, os.Geteuid() == 0},
		{"different effective ID", 42, 43, true},
		{"different real ID", 43, 42, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			err := changeProcessID(42, tc.real, tc.effective, func(target int) error {
				called = true
				if target != 42 {
					t.Fatalf("attempted to set ID %d", target)
				}
				return syscall.EPERM
			})
			if called != tc.wantCall || (err == syscall.EPERM) != tc.wantCall {
				t.Fatalf("called=%v err=%v, want syscall attempted=%v", called, err, tc.wantCall)
			}
		})
	}
}
