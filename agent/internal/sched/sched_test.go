package sched

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFuzzStopsAtTheReserveAndModelDoesNot(t *testing.T) {
	s := New(4, 2)
	ctx := context.Background()
	// Two fuzz jobs fit (4 free > 2, then 3 free > 2); the third must wait.
	for i := 0; i < 2; i++ {
		if err := s.Acquire(ctx, Fuzz); err != nil {
			t.Fatal(err)
		}
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := s.Acquire(short, Fuzz); err == nil {
		t.Fatal("fuzz work must not take a reserved slot")
	}
	// Model work takes the reserved slots without waiting.
	for i := 0; i < 2; i++ {
		if err := s.Acquire(ctx, Model); err != nil {
			t.Fatal(err)
		}
	}
	if total, fuzz := s.Busy(); total != 4 || fuzz != 2 {
		t.Fatalf("busy %d/%d", total, fuzz)
	}
	// Releasing a fuzz slot does not let fuzz back in while model work holds
	// the rest: 1 free is not above the reserve.
	s.Release(Fuzz)
	short2, cancel2 := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel2()
	if err := s.Acquire(short2, Fuzz); err == nil {
		t.Fatal("fuzz must stay out while free slots do not exceed the reserve")
	}
	if err := s.Acquire(ctx, Model); err != nil {
		t.Fatal(err)
	}
}

// TestFuzzCannotStarveModel keeps a crowd of fuzz workers hammering the
// scheduler and checks that every model request is served promptly.
func TestFuzzCannotStarveModel(t *testing.T) {
	s := New(3, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				if err := s.Acquire(ctx, Fuzz); err != nil {
					return
				}
				time.Sleep(2 * time.Millisecond)
				s.Release(Fuzz)
			}
		}()
	}
	var worst int64
	for i := 0; i < 30; i++ {
		started := time.Now()
		if err := s.Acquire(ctx, Model); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(started).Milliseconds(); d > worst {
			worst = d
		}
		if _, fuzz := s.Busy(); fuzz > 2 {
			t.Fatalf("fuzz holds %d slots, reserve is 1 of 3", fuzz)
		}
		time.Sleep(time.Millisecond)
		s.Release(Model)
	}
	cancel()
	wg.Wait()
	// Fuzz holds at most two slots at any time, so the third is free or
	// becomes free within one fuzz job (2 ms). A generous bound catches a
	// real starvation, not scheduler jitter.
	if worst > 200 {
		t.Fatalf("a model request waited %d ms behind fuzz work", worst)
	}
}

func TestAcquireHonoursCancellation(t *testing.T) {
	s := New(1, 0)
	if err := s.Acquire(context.Background(), Model); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var done atomic.Bool
	go func() {
		_ = s.Acquire(ctx, Model)
		done.Store(true)
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	deadline := time.Now().Add(time.Second)
	for !done.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !done.Load() {
		t.Fatal("a cancelled waiter must return")
	}
	s.Release(Model)
	if total, _ := s.Busy(); total != 0 {
		t.Fatalf("a cancelled waiter must hold nothing, busy=%d", total)
	}
}

func TestDefaults(t *testing.T) {
	s := New(0, -1)
	if s.Slots() < 1 || s.Reserve() >= s.Slots() {
		t.Fatalf("slots %d reserve %d", s.Slots(), s.Reserve())
	}
	if s := New(2, 5); s.Reserve() != 1 {
		t.Fatalf("reserve must leave one slot for fuzz work, got %d", s.Reserve())
	}
}
