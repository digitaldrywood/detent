package boardops

import (
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const defaultShippedWindow = "24h"

func shippedWindow(value string) (string, error) {
	switch value {
	case "1h", "7d":
		return value, nil
	case "", defaultShippedWindow, "48h", "14d", "all":
		return defaultShippedWindow, nil
	default:
		return "", hubapi.NativePublicInvalid("completed_window supports 1h,24h,7d")
	}
}

func applyShippedWindows(summary *tracker.NativeWorkSummary, windows []tracker.NativeShippedWindow, selected string) {
	summary.ShippedWindows = windows
	for _, window := range windows {
		if window.Window == selected {
			summary.Completed, summary.Done, summary.Cancelled = window.Shipped, window.Done, window.Cancelled
		}
	}
}
