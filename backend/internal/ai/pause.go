package ai

import (
	"context"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type pauseStore interface {
	AIPaused(context.Context) (bool, error)
	SetAIPaused(context.Context, string, string, bool) (int, error)
}

// PauseController owns cancellation for the single backend process. Database
// fences separately protect job leases, collection claims and approved writes.
type PauseController struct {
	store      pauseStore
	scheduler  *Scheduler
	transition sync.Mutex
	mu         sync.Mutex
	paused     bool
	active     map[context.Context]context.CancelFunc
}

func NewPauseController(ctx context.Context, store pauseStore, scheduler *Scheduler) *PauseController {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	paused, err := store.AIPaused(ctx)
	p := &PauseController{store: store, scheduler: scheduler, paused: paused || err != nil, active: make(map[context.Context]context.CancelFunc)}
	if scheduler != nil {
		scheduler.Pause = p
	}
	return p
}

func (p *PauseController) Paused() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused
}

// Work registers a cancelable unit before it can perform I/O. Call stop even
// after cancellation. Resume never reattaches an earlier request.
func (p *PauseController) Work(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if p == nil {
		work, cancel := context.WithCancel(ctx)
		return work, cancel, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused {
		return nil, nil, contract.ErrDispatchDenied
	}
	work, cancel := context.WithCancel(ctx)
	p.active[work] = cancel
	return work, func() {
		cancel()
		p.mu.Lock()
		delete(p.active, work)
		p.mu.Unlock()
	}, nil
}

// Set closes the local gate before waiting for the queue lock. Never let
// samples collected during a pause release background work on resume.
func (p *PauseController) Set(ctx context.Context, actor, cluster string, paused bool) (int, error) {
	p.transition.Lock()
	defer p.transition.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	wasPaused := p.Paused()
	if paused {
		p.setLocal(true)
	}
	n, err := p.store.SetAIPaused(ctx, actor, cluster, paused)
	if err != nil {
		// A lost commit response can leave either state durable. Fail closed
		// if the database also cannot confirm the committed value.
		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		state, readErr := p.store.AIPaused(read)
		paused = state || readErr != nil
	}
	if !paused && wasPaused && p.scheduler != nil {
		s := p.scheduler
		s.mu.Lock()
		s.pause()
		s.last = time.Now()
		s.mu.Unlock()
	}
	p.setLocal(paused)
	return n, err
}

func (p *PauseController) setLocal(paused bool) {
	p.mu.Lock()
	p.paused = paused
	if paused {
		for _, cancel := range p.active {
			cancel()
		}
		clear(p.active)
	}
	p.mu.Unlock()
}
