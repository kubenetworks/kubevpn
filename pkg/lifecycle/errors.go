package lifecycle

import "errors"

var (
	ErrParentDeleting           = errors.New("parent resource is deleting")
	ErrResourceConflict         = errors.New("resource lifecycle conflict")
	ErrAlreadyExists            = errors.New("resource already exists")
	ErrDependencyCleanupPending = errors.New("resource dependency cleanup is pending")
)
