//go:build windows

package disksource

import (
	"time"

	"github.com/kopia/kopia/internal/clock"
)

// watchForPauses checks every interval, until stop is closed, whether the
// process went without running for more than gap, and logs when: a computer
// that sleeps or stands by stops the process, as a laptop in modern standby
// does even while a run asks it to stay awake. The wall clock is compared,
// since the monotonic clock may leave out the time the computer slept.
func watchForPauses(stop <-chan struct{}, interval, gap time.Duration, logf func(string, ...any)) {
	t := time.NewTicker(interval)
	defer t.Stop()

	watchForPausesWith(stop, t.C, gap, func() time.Time { return clock.Now().Round(0) }, logf)
}

func watchForPausesWith(stop <-chan struct{}, ticks <-chan time.Time, gap time.Duration, now func() time.Time, logf func(string, ...any)) {
	last := now()

	for {
		select {
		case <-stop:
			return
		case <-ticks:
		}

		t := now()

		if t.Sub(last) > gap {
			logf("The computer slept or stood by from %v to %v, so the image run did not run for %v.",
				last.Local().Format(time.TimeOnly), t.Local().Format(time.TimeOnly), t.Sub(last).Round(time.Second))
		}

		last = t
	}
}
