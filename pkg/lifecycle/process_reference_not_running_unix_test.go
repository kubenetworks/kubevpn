//go:build unix

package lifecycle

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestProcessReferencePlatformNotRunningError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "no such process", err: unix.ESRCH, want: true},
		{name: "missing proc stat", err: &os.PathError{Op: "open", Path: "/proc/123/stat", Err: unix.ENOENT}, want: true},
		{name: "short darwin sysctl result", err: unix.EIO, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := processReferenceNotRunning(test.err); got != test.want {
				t.Fatalf("processReferenceNotRunning(%v)=%t, want %t", test.err, got, test.want)
			}
		})
	}
}
