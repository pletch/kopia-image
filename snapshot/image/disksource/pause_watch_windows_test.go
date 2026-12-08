package disksource

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A check that comes much later than due is logged as a pause; checks on
// time are not.
func TestWatchForPauses(t *testing.T) {
	stop := make(chan struct{})
	ticks := make(chan time.Time)

	base := time.Date(2026, 12, 8, 23, 59, 50, 0, time.Local)
	times := []time.Time{
		base,                                   // start
		base.Add(15 * time.Second),             // on time
		base.Add(30 * time.Second),             // on time
		base.Add(3*time.Hour + 30*time.Second), // standby
		base.Add(3*time.Hour + 45*time.Second), // on time
	}

	i := 0
	now := func() time.Time {
		v := times[i]
		i++

		return v
	}

	var logged []string

	done := make(chan struct{})

	go func() {
		defer close(done)

		watchForPausesWith(stop, ticks, 2*time.Minute, now, func(format string, args ...any) {
			logged = append(logged, fmt.Sprintf(format, args...))
		})
	}()

	for range len(times) - 1 {
		ticks <- time.Time{}
	}

	close(stop)
	<-done

	require.Len(t, logged, 1)
	require.Contains(t, logged[0], base.Add(30*time.Second).Format(time.TimeOnly))
	require.Contains(t, logged[0], "3h0m0s")
}
