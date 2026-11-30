//go:build !linux && !windows && !darwin

package health

import (
	"context"
	"fmt"
	"runtime"
)

func collectSystemSnapshot(context.Context) (Snapshot, error) {
	return Snapshot{}, fmt.Errorf("health snapshot is not supported on %s", runtime.GOOS)
}
