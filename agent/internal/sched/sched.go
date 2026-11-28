// Package sched hands out runner slots with two priorities. Model-assisted
// work (a gate check of an input the model just produced) must never wait
// for the fuzzer: an agent session is holding a conversation and a wall-clock
// budget open on the other side. Fuzzer work fills whatever is left, and only
// while more than a reserved number of slots stay free, so that a burst of
// model candidates always finds room immediately.
package sched

import (
	"context"
	"runtime"
	"sync"
)

// Priority of a request.
type Priority int

const (
	// Model work acquires as soon as any slot is free.
	Model Priority = iota
	// Fuzz work acquires only while free slots exceed the reserve.
	Fuzz
)

// Scheduler is a counting semaphore with a reserve for the higher priority.
type Scheduler struct {
	slots   int
	reserve int

	mu   sync.Mutex
	cond *sync.Cond
	busy int
	// fuzzBusy counts the slots held by fuzz work, for status lines.
	fuzzBusy int
}

// New returns a scheduler with the given number of slots, of which reserve
// are kept for model work. Non-positive values take the defaults: NumCPU-1
// slots (at least 1) and a reserve of 2, capped at the slot count minus one
// so that fuzz work can run at all on a small machine.
func New(slots, reserve int) *Scheduler {
	if slots <= 0 {
		slots = runtime.NumCPU() - 1
	}
	if slots < 1 {
		slots = 1
	}
	if reserve < 0 {
		reserve = 2
	}
	if reserve >= slots {
		reserve = slots - 1
	}
	s := &Scheduler{slots: slots, reserve: reserve}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// Slots is the total number of slots.
func (s *Scheduler) Slots() int { return s.slots }

// Reserve is the number of slots fuzz work never takes.
func (s *Scheduler) Reserve() int { return s.reserve }

// Acquire blocks until a slot is available at the given priority or the
// context ends. It returns the context's error in the latter case and nothing
// is held.
func (s *Scheduler) Acquire(ctx context.Context, p Priority) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A cancelled context must wake the waiter; the cond has no other way
	// to learn about it.
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()

	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.canTake(p) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.cond.Wait()
	}
	s.busy++
	if p == Fuzz {
		s.fuzzBusy++
	}
	return nil
}

func (s *Scheduler) canTake(p Priority) bool {
	free := s.slots - s.busy
	if p == Model {
		return free > 0
	}
	return free > s.reserve
}

// Release returns a slot taken with the given priority.
func (s *Scheduler) Release(p Priority) {
	s.mu.Lock()
	s.busy--
	if p == Fuzz {
		s.fuzzBusy--
	}
	s.cond.Broadcast()
	s.mu.Unlock()
}

// Busy reports the slots in use, in total and by fuzz work.
func (s *Scheduler) Busy() (total, fuzz int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy, s.fuzzBusy
}
