package agent

import (
	"context"
	"fmt"
	"sync"
)

// sessionLocks serializes runs on one session key within an AgentLoop.
// Every run loads the history, appends to it and saves the whole slice, so
// two concurrent runs on one key (double submit, two tabs, a retrying
// client) would each save over the other and lose a turn.
//
// Each key holds a one-slot channel rather than a sync.Mutex so a waiter
// can give up when its ctx ends. Entries are reference counted and removed
// when the last holder or waiter leaves, so the map is bounded by the
// number of sessions active at once, not by every key ever seen.
//
// The lock is per process. Hosts running several replicas against one
// shared store still need to route a session to one replica.
type sessionLocks struct {
	mu sync.Mutex
	m  map[string]*sessionLock
}

type sessionLock struct {
	slot chan struct{}
	refs int // holders plus waiters; guarded by sessionLocks.mu
}

// lock blocks until sessionKey is free or ctx ends. On success the caller
// must call unlock with the returned handle exactly once.
func (s *sessionLocks) lock(ctx context.Context, sessionKey string) (*sessionLock, error) {
	s.mu.Lock()
	if s.m == nil {
		s.m = make(map[string]*sessionLock)
	}
	l := s.m[sessionKey]
	if l == nil {
		l = &sessionLock{slot: make(chan struct{}, 1)}
		s.m[sessionKey] = l
	}
	l.refs++
	s.mu.Unlock()

	// Uncontended fast path first: a free key is taken whatever the ctx, so
	// a cancelled run still reaches the loop and reports cancellation the
	// usual way instead of losing a coin flip in the select below.
	select {
	case l.slot <- struct{}{}:
		return l, nil
	default:
	}
	select {
	case l.slot <- struct{}{}:
		return l, nil
	case <-ctx.Done():
		s.release(sessionKey, l)
		return nil, fmt.Errorf("%w: wait for session %q: %w", ErrContextCancelled, sessionKey, ctx.Err())
	}
}

// unlock frees sessionKey for the next waiter.
func (s *sessionLocks) unlock(sessionKey string, l *sessionLock) {
	<-l.slot
	s.release(sessionKey, l)
}

func (s *sessionLocks) release(sessionKey string, l *sessionLock) {
	s.mu.Lock()
	if l.refs--; l.refs == 0 {
		delete(s.m, sessionKey)
	}
	s.mu.Unlock()
}

// lockSession takes sessionKey's run lock, or emits the ctx error and
// reports false. The returned func releases the lock.
func (al *AgentLoop) lockSession(ctx context.Context, sessionKey string, streamChan chan<- StreamEvent) (func(), bool) {
	l, err := al.runLocks.lock(ctx, sessionKey)
	if err != nil {
		al.emit(ctx, sessionKey, streamChan, errEvent(err))
		return nil, false
	}
	return func() { al.runLocks.unlock(sessionKey, l) }, true
}
