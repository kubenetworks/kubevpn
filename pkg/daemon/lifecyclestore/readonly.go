package lifecyclestore

import "github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"

// ReadOnlySnapshotProvider reads either lifecycle snapshot format without
// opening a writable Store or migrating legacy data on disk.
type ReadOnlySnapshotProvider struct {
	PrimaryPath string
	LegacyPath  string
}

func (p ReadOnlySnapshotProvider) Snapshot() (lifecycle.State, error) {
	return ReadEither(p.PrimaryPath, p.LegacyPath)
}
