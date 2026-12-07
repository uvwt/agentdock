//go:build !windows

package desktopruntime

import (
	"context"
	"log/slog"
)

func WatchNamedTunnel(context.Context, string, *slog.Logger) {}
