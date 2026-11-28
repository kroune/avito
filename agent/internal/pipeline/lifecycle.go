package pipeline

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"hackagent/internal/model"
)

// Lifecycle tracks active pair workers and stops a worker when any source
// stores a proof for its pair. It also supplies the solved-set snapshot shown
// to the remaining model sessions before their next turn.
type Lifecycle struct {
	mu     sync.Mutex
	nextID uint64
	active map[pairKey]map[uint64]context.CancelFunc
	solved map[int]map[string]bool
}

type pairKey struct {
	taskID int
	target string
}

func NewLifecycle() *Lifecycle {
	return &Lifecycle{
		active: map[pairKey]map[uint64]context.CancelFunc{},
		solved: map[int]map[string]bool{},
	}
}

// Bind registers a pair worker. The returned cancel function must be deferred
// by the worker; it both unregisters the worker and cancels its context.
func (l *Lifecycle) Bind(ctx context.Context, taskID int, target string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	key := pairKey{taskID: taskID, target: target}

	l.mu.Lock()
	if l.solved[taskID][target] {
		l.mu.Unlock()
		cancel()
		return ctx, cancel
	}
	l.nextID++
	id := l.nextID
	if l.active[key] == nil {
		l.active[key] = map[uint64]context.CancelFunc{}
	}
	l.active[key][id] = cancel
	l.mu.Unlock()

	return ctx, func() {
		cancel()
		l.mu.Lock()
		delete(l.active[key], id)
		if len(l.active[key]) == 0 {
			delete(l.active, key)
		}
		l.mu.Unlock()
	}
}

// Proof records a newly stored proof and cancels workers attacking that pair.
func (l *Lifecycle) Proof(c model.Candidate) {
	if !c.Accepted {
		return
	}
	key := pairKey{taskID: c.TaskID, target: c.Target}
	l.mu.Lock()
	if l.solved[c.TaskID] == nil {
		l.solved[c.TaskID] = map[string]bool{}
	}
	l.solved[c.TaskID][c.Target] = true
	var cancels []context.CancelFunc
	for _, cancel := range l.active[key] {
		cancels = append(cancels, cancel)
	}
	l.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// IsSolved reports a server-confirmed hack, never a merely local candidate.
func (l *Lifecycle) IsSolved(taskID int, target string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.solved[taskID][target]
}

// Status renders new information for the other sessions of this task. The
// agent loop only injects it when the text changes.
func (l *Lifecycle) Status(taskID int, currentTarget string) string {
	l.mu.Lock()
	var solved []string
	for target := range l.solved[taskID] {
		if target != currentTarget {
			solved = append(solved, target)
		}
	}
	l.mu.Unlock()
	if len(solved) == 0 {
		return ""
	}
	sort.Strings(solved)
	return fmt.Sprintf("Task status update: countertests have already been found for %s. Do not repeat work on those solutions. Your current target is %s.", strings.Join(solved, ", "), currentTarget)
}
