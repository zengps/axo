package orchestrator

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

// Sentinel errors returned by ChannelLimiter.Acquire.
var (
	// ErrChannelQueueFull is returned when the wait queue is full at acquire time.
	ErrChannelQueueFull = errors.New("channel concurrency queue full")
	// ErrChannelQueueTimeout is returned when the per-channel queue timeout elapses
	// while a request is still waiting for a slot.
	ErrChannelQueueTimeout = errors.New("channel concurrency queue wait timeout")
)

// ChannelLimiter provides per-channel admission control as a hard blocking
// semaphore: at most `capacity` requests are in flight at once, and excess
// requests wait in a FIFO queue. The in-flight counter never exceeds capacity,
// so the cap is strict regardless of queue mode.
//
//   - Bounded queue (queueSize > 0): up to queueSize requests wait; further
//     arrivals get ErrChannelQueueFull immediately.
//   - Unbounded queue (queueSize <= 0): excess requests always wait and are never
//     rejected. This is the default when no QueueSize is configured.
//
// Every waiter additionally honors an optional per-channel timeout
// (ErrChannelQueueTimeout) and the caller's context.
//
// Caller must ensure capacity > 0.
type ChannelLimiter struct {
	capacity  int
	queueSize int
	timeout   time.Duration

	mu       *sync.Mutex // shared by limiters in the same manager, never held while waiting
	inFlight int
	waiters  *list.List // FIFO of *slotReq; populated whenever inFlight >= capacity (bounded and unbounded queues alike).
	overflow list.List  // FIFO interest from other home queues; not additional waiters/slots
}

// slotReq is a single waiter in the FIFO queue. Release closes ch to transfer
// slot ownership directly to that waiter.
type slotReq struct {
	ch      chan struct{}
	home    *ChannelLimiter
	elem    *list.Element
	links   []overflowLink
	granted *ChannelLimiter
}

type overflowLink struct {
	lim  *ChannelLimiter
	elem *list.Element
}

// NewChannelLimiter creates a limiter. timeoutMs == 0 means "no per-channel timeout"
// and the caller's context becomes the only deadline.
func NewChannelLimiter(capacity, queueSize int, timeoutMs int64) *ChannelLimiter {
	return &ChannelLimiter{
		capacity:  capacity,
		queueSize: queueSize,
		timeout:   time.Duration(timeoutMs) * time.Millisecond,
		mu:        new(sync.Mutex),
		waiters:   list.New(),
	}
}

// Fast path avoids inspecting alternates while the preferred route has room.
func (l *ChannelLimiter) tryAcquire() bool {
	if l == nil {
		return true // unlimited
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight >= l.capacity {
		return false
	}
	l.inFlight++
	return true
}

// Acquire requests a slot. Returning nil means a slot was granted and Release
// MUST be called exactly once to give it back. Any non-nil error means no slot
// was acquired and Release must NOT be called.
//
// Possible non-nil errors:
//   - ErrChannelQueueFull when a bounded queue has no remaining capacity at entry time
//   - ErrChannelQueueTimeout when the per-channel timeout elapses while waiting
//   - ctx.Err() when the caller's context is cancelled (overrides the timeout)
func (l *ChannelLimiter) Acquire(ctx context.Context) error {
	_, err := acquireInOrder(ctx, []*ChannelLimiter{l})
	return err
}

// acquireInOrder uses one manager's native semaphores. A nil limiter is an
// unlimited route. Selection and reservation (or entry into ONE home FIFO)
// are one critical section; concurrent rankings cannot spend the same slot.
func acquireInOrder(ctx context.Context, order []*ChannelLimiter) (*ChannelLimiter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	home := order[0]
	if home == nil {
		return nil, nil
	}
	home.mu.Lock()
	for _, l := range order {
		if l == nil || l.inFlight < l.capacity {
			if l != nil {
				l.inFlight++
			}
			home.mu.Unlock()
			return l, nil
		}
	}
	if home.queueSize > 0 && home.waiters.Len() >= home.queueSize {
		home.mu.Unlock()
		return nil, ErrChannelQueueFull
	}
	req := &slotReq{ch: make(chan struct{}), home: home}
	req.elem = home.waiters.PushBack(req)
	for _, l := range order[1:] {
		req.links = append(req.links, overflowLink{l, l.overflow.PushBack(req)})
	}
	home.mu.Unlock()
	endQueued := trackRequestStage(ctx, activityQueued)
	defer endQueued()

	waitCtx := ctx
	if home.timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, home.timeout)
		defer cancel()
	}
	select {
	case <-req.ch:
	case <-waitCtx.Done():
	}
	home.mu.Lock()
	defer home.mu.Unlock()
	if err := waitCtx.Err(); err != nil {
		if req.granted != nil {
			req.granted.releaseLocked() // grant raced cancellation: transfer exactly once
		} else {
			req.unlinkLocked()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrChannelQueueTimeout
	}
	return req.granted, nil
}

func (r *slotReq) unlinkLocked() {
	r.home.waiters.Remove(r.elem)
	for _, link := range r.links {
		link.lim.overflow.Remove(link.elem)
	}
}

// Release returns one slot. It transfers the slot directly to the head waiter
// (FIFO fairness) when one is queued; otherwise it decrements inFlight. Guards
// against decrementing below zero so an unmatched Release is a no-op rather than
// a panic.
func (l *ChannelLimiter) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.releaseLocked()
}

func (l *ChannelLimiter) releaseLocked() {
	// Always serve this channel's own FIFO first. Otherwise offer the slot
	// to the oldest overflow request that can use it, before new arrivals.
	e := l.waiters.Front()
	if e == nil {
		e = l.overflow.Front()
	}
	if e != nil {
		//nolint:forcetypeassert // Both lists only ever contain *slotReq.
		r := e.Value.(*slotReq)
		r.unlinkLocked()
		r.granted = l
		close(r.ch)
		return
	}

	if l.inFlight > 0 {
		l.inFlight--
	}
}

// Stats returns the current in-flight and waiting counts. Used by the load
// balancer scoring layer.
func (l *ChannelLimiter) Stats() (inFlight, waiting int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.inFlight, l.waiters.Len()
}
