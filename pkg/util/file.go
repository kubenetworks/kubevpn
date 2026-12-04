package util

import (
	"fmt"
	"os"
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
