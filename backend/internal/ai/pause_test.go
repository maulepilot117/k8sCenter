package ai

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type pauseFixture struct {
	paused bool
	err    error
}

func (f *pauseFixture) AIPaused(context.Context) (bool, error) { return f.paused, f.err }
func (f *pauseFixture) SetAIPaused(_ context.Context, _, _ string, paused bool) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.paused = paused
	return 0, nil
}

func TestAIPauseRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
		p := NewPauseController(ctx, &pauseFixture{}, s)
		set := func(paused bool) {
			t.Helper()
			if _, err := p.Set(ctx, "admin", "local", paused); err != nil {
				t.Fatal(err)
			}
		}
		sample := func() { time.Sleep(15 * time.Second); s.Observe(healthyPressure()) }
		s.Observe(healthyPressure())
		wantClaim(t, s, "shared", "background")
		old, stop, err := p.Work(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		set(true)
		for range 10 {
			sample()
		}
		wantClaim(t, s, "shared", "")
		wantClaim(t, s, "interactive", "")
		if _, _, err := p.Work(ctx); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Fatal("admitted paused work", err)
		}
		set(false)
		if old.Err() == nil {
			t.Fatal("revived old request")
		}
		wantClaim(t, s, "shared", "interactive")
		for range 4 {
			sample()
			wantClaim(t, s, "background", "")
		}
		sample()
		wantClaim(t, s, "background", "background")
		wantClaim(t, s, "background", "")
		for range 5 {
			sample()
		}
		wantClaim(t, s, "background", "background")
		wantClaim(t, s, "background", "background")
	})
}

func TestAIPauseUnavailable(t *testing.T) {
	ctx := t.Context()
	f := &pauseFixture{err: contract.ErrDispatchUnavailable}
	p := NewPauseController(ctx, f, nil)
	if !p.Paused() {
		t.Fatal("startup opened without durable state")
	}
	if _, err := p.Set(ctx, "admin", "local", false); err == nil || !p.Paused() {
		t.Fatal("failed resume opened gate")
	}
	f.err = nil
	if _, err := p.Set(ctx, "admin", "local", false); err != nil || p.Paused() {
		t.Fatal("could not recover", err)
	}
}

type blockedPauseStore struct {
	pauseFixture
	check func()
}

func (f *blockedPauseStore) SetAIPaused(ctx context.Context, actor, cluster string, paused bool) (int, error) {
	f.check()
	return f.pauseFixture.SetAIPaused(ctx, actor, cluster, paused)
}

func TestAIPauseBeforeDatabaseWait(t *testing.T) {
	ctx := t.Context()
	f := &blockedPauseStore{}
	p := NewPauseController(ctx, f, nil)
	work, stop, err := p.Work(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	f.check = func() {
		if !p.Paused() || work.Err() == nil {
			t.Fatal("work can still submit while pause waits for the queue lock")
		}
	}
	if _, err := p.Set(ctx, "admin", "local", true); err != nil {
		t.Fatal(err)
	}
}
