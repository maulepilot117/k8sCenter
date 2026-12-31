package store

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgx exposes cumulative contention and cancellation but does not
// distinguish an acquisition timeout from caller cancellation. Do not
// retain statement text, request metadata or any user/cluster labels.
type poolPressure struct {
	logger   *slog.Logger
	next     atomic.Int64
	timeouts atomic.Uint64
}

// pgx discovers the pool tracer on the QueryTracer. No per-query state.
func (*poolPressure) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (*poolPressure) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (*poolPressure) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return ctx
}
func (p *poolPressure) TraceAcquireEnd(_ context.Context, pool *pgxpool.Pool, d pgxpool.TraceAcquireEndData) {
	if errors.Is(d.Err, context.DeadlineExceeded) {
		p.timeouts.Add(1)
	}
	now := time.Now().Unix()
	due := p.next.Load()
	if now < due || !p.next.CompareAndSwap(due, now+60) {
		return
	}
	st := pool.Stat()
	p.logger.Info("database pool pressure", "acquired", st.AcquiredConns(), "max", st.MaxConns(), "acquires_total", st.AcquireCount(), "waits_total", st.EmptyAcquireCount(), "wait_seconds_total", st.EmptyAcquireWaitTime().Seconds(), "canceled_total", st.CanceledAcquireCount(), "timeouts_total", p.timeouts.Load())
}
