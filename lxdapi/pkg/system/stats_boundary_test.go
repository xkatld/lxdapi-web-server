package system

import (
	"math"
	"testing"
)

func TestCounter_rate_handles_reset_and_overflow(t *testing.T) {
	for _, trial := range []struct {
		current  uint64
		previous uint64
		seconds  float64
		want     uint64
	}{
		{5, 10, 1, 0}, {2, 1, 0, 0}, {110, 100, 2, 5}, {math.MaxUint64, 0, 0.5, math.MaxUint64},
	} {
		if got := counter_rate(trial.current, trial.previous, trial.seconds); got != trial.want {
			t.Errorf("流量速率错误，实际 %d，预期 %d", got, trial.want)
		}
	}
}
