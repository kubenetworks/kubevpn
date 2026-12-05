package lifecycle

import (
	"errors"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

var (
	ErrParentDeleting = errors.New("parent resource is deleting")
	// ErrResourceConflict remains as an alias for lifecycle package compatibility.
	ErrResourceConflict         = config.ErrResourceConflict
	ErrAlreadyExists            = errors.New("resource already exists")
	ErrDependencyCleanupPending = errors.New("resource dependency cleanup is pending")
)
