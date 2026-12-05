package server

import (
	"context"
	"runtime/debug"
	"sync"

	"github.com/kopia/kopia/repo"
)

// backgroundWork runs work that reads the server's repository in the
// background, and stops it before the repository is closed: reading a
// closed repository may fault, since its index is mapped into memory.
type backgroundWork struct {
	mu sync.Mutex

	// rep is the repository the work reads, and ctx is canceled when the
	// work stops; nil while none may start.
	// +checklocks:mu
	rep repo.Repository
	// +checklocks:mu
	ctx context.Context //nolint:containedctx
	// +checklocks:mu
	cancel context.CancelFunc

	running sync.WaitGroup
}

// start lets work that reads rep start, until stop, with a context derived
// from parent.
func (b *backgroundWork) start(parent context.Context, rep repo.Repository) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.rep = rep
	b.ctx, b.cancel = context.WithCancel(context.WithoutCancel(parent))
}

// spawn runs f in the background with the repository, unless work may not
// start, and reports whether it does. f should return soon once its context
// is canceled.
func (b *backgroundWork) spawn(f func(ctx context.Context, rep repo.Repository)) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.ctx == nil {
		return false
	}

	ctx, rep := b.ctx, b.rep

	b.running.Go(func() {
		// background work reads images any client may have written: a bug
		// on one is logged, and the server keeps serving
		defer func() {
			if r := recover(); r != nil {
				userLog(ctx).Errorf("background work failed: %v\n%s", r, debug.Stack())
			}
		}()

		f(ctx, rep)
	})

	return true
}

// stop cancels the work that runs, waits for it to return, and lets no more
// start until start.
func (b *backgroundWork) stop() {
	b.mu.Lock()

	if b.cancel != nil {
		b.cancel()
	}

	b.rep, b.ctx, b.cancel = nil, nil, nil
	b.mu.Unlock()

	b.running.Wait()
}
