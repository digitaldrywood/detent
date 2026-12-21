package hostmetrics

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hostpressure"
)

func readPressure(ctx context.Context, sample *reading) {
	pressure, err := hostpressure.ReadMemory(ctx)
	if err == nil {
		sample.pressureLevel, sample.pressureOK = uint32(pressure.Level), true
	}
}
