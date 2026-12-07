//go:build windows

package lifecycle

import (
	"fmt"
	"testing"

	"golang.org/x/sys/windows"
)

func TestProcessReferencePlatformNotRunningError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nonexistent process", err: fmt.Errorf("could not get CreationDate: %w", windows.ERROR_INVALID_PARAMETER), want: true},
		{name: "permission denied", err: windows.ERROR_ACCESS_DENIED, want: false},
		{name: "invalid handle", err: windows.ERROR_INVALID_HANDLE, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := processReferenceNotRunning(test.err); got != test.want {
				t.Fatalf("processReferenceNotRunning(%v)=%t, want %t", test.err, got, test.want)
			}
		})
	}
}
