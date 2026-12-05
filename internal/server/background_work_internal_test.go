package server

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/testlogging"
	"github.com/kopia/kopia/repo"
)

// Work that reads a repository is canceled and waited for before stop
// returns, so that the repository can be closed; none starts after.
func TestBackgroundWork_stopWaitsForWork(t *testing.T) {
	var (
		b        backgroundWork
		finished atomic.Bool
	)

	// none starts before start
	require.False(t, b.spawn(func(context.Context, repo.Repository) {}))

	b.start(testlogging.Context(t), nil)

	started := make(chan struct{})

	require.True(t, b.spawn(func(ctx context.Context, _ repo.Repository) {
		close(started)
		<-ctx.Done()
		finished.Store(true)
	}))

	<-started
	b.stop()

	require.True(t, finished.Load(), "stop returns once the work has")
	require.False(t, b.spawn(func(context.Context, repo.Repository) {}))
}
