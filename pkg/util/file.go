package util

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

// ParseDirMapping splits a "local:remote" directory mapping string.
func ParseDirMapping(dir string) (local, remote string, err error) {
	index := strings.LastIndex(dir, ":")
	if index < 0 {
		err = fmt.Errorf("directory mapping is invalid: %s: %w", dir, config.ErrInvalidArgument)
		return
	}
	local = dir[:index]
	_, err = os.Stat(local)
	if err != nil {
		return
	}
	remote = dir[index+1:]
	return
}

// CleanupTempKubeConfigFile removes all temporary kubeconfig files from the KubeVPN temp directory.
func CleanupTempKubeConfigFile() error {
	return cleanupTempFilesIn(config.GetTempPath())
}

// cleanupTempFilesIn removes every regular file under dir (keeping directories).
// A missing dir is not an error — there is simply nothing to clean.
func cleanupTempFilesIn(dir string) error {
	return filepath.WalkDir(dir, func(path string, info fs.DirEntry, err error) error {
		// WalkDir passes a non-nil err (and a nil info) when it cannot stat an
		// entry — most notably the root dir itself when it does not exist.
		// Dereferencing info.IsDir() here would panic, so handle err first.
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.IsDir() {
			return nil
		}
		return os.Remove(path)
	})
}
