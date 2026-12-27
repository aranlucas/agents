package agui

import (
	"context"
	"errors"
	"sync"
)

const (
	maximumActiveReplayBytes  = 8 << 20
	maximumActiveReplayEvents = 16 << 10
	terminalReplayByteReserve = 64 << 10
	terminalEventReserve      = 16
)

// ErrActiveRunExists reports that the thread already has a run in progress or
// is being deleted.
var ErrActiveRunExists = errors.New("AG-UI run already active")

var errActiveReplayLimit = errors.New("active AG-UI replay limit exceeded")

type runKey struct {
	AppName    string
	AgentRoute string
	UserID     string
	ThreadID   string
}

// activeRuns owns process-local execution control and replay. The gateway
// serves one SQLite replica, so a run's owner and its replay followers always
// share this process.
type activeRuns struct {
	mu   sync.Mutex
	runs map[runKey]*activeRun
	// held counts the deletions in progress per thread. A held thread cannot
	// start a run, which would write rows behind the deletion.
	held map[runKey]int
}

type activeRun struct {
	mu       sync.Mutex
	cancel   context.CancelFunc
	events   [][]byte
	bytes    int
	changed  chan struct{}
	done     bool
	terminal bool
}

type activeRunLease struct {
	owner *activeRuns
	key   runKey
	run   *activeRun
}

func newActiveRuns() *activeRuns {
	return &activeRuns{runs: make(map[runKey]*activeRun), held: make(map[runKey]int)}
}

func (r *activeRuns) start(key runKey, cancel context.CancelFunc) (*activeRunLease, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.runs[key]; exists || r.held[key] > 0 {
		return nil, ErrActiveRunExists
	}
	started := &activeRun{cancel: cancel, changed: make(chan struct{})}
	r.runs[key] = started
	return &activeRunLease{owner: r, key: key, run: started}, nil
}

func (r *activeRuns) lookup(key runKey) *activeRun {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs[key]
}

// stop cancels the thread's run in this process and reports whether one exists.
func (r *activeRuns) stop(key runKey) bool {
	run := r.lookup(key)
	if run == nil {
		return false
	}
	run.cancel()
	return true
}

// stopAndHold cancels the thread's run in this process, waits until it can no
// longer write, and keeps new runs from starting until release is called.
// Canceling alone is not enough: a tool that is already running may still save.
func (r *activeRuns) stopAndHold(ctx context.Context, key runKey) (release func(), err error) {
	r.mu.Lock()
	r.held[key]++
	run := r.runs[key]
	r.mu.Unlock()
	release = func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.held[key]--; r.held[key] == 0 {
			delete(r.held, key)
		}
	}
	if run == nil {
		return release, nil
	}
	run.cancel()
	for {
		run.mu.Lock()
		done, changed := run.done, run.changed
		run.mu.Unlock()
		if done {
			return release, nil
		}
		select {
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (l *activeRunLease) publish(encoded []byte, terminal bool) error {
	if l == nil || len(encoded) == 0 {
		return nil
	}
	l.run.mu.Lock()
	defer l.run.mu.Unlock()
	if l.run.done || l.run.terminal {
		return errEventAfterTerminal
	}
	byteLimit := maximumActiveReplayBytes - terminalReplayByteReserve
	eventLimit := maximumActiveReplayEvents - terminalEventReserve
	if terminal {
		byteLimit = maximumActiveReplayBytes
		eventLimit = maximumActiveReplayEvents
	}
	if l.run.bytes+len(encoded) > byteLimit || len(l.run.events)+1 > eventLimit {
		return errActiveReplayLimit
	}
	l.run.events = append(l.run.events, append([]byte(nil), encoded...))
	l.run.bytes += len(encoded)
	l.run.terminal = terminal
	close(l.run.changed)
	l.run.changed = make(chan struct{})
	return nil
}

func (l *activeRunLease) finish() {
	if l == nil {
		return
	}
	l.run.mu.Lock()
	if !l.run.done {
		l.run.done = true
		close(l.run.changed)
	}
	l.run.mu.Unlock()

	l.owner.mu.Lock()
	if l.owner.runs[l.key] == l.run {
		delete(l.owner.runs, l.key)
	}
	l.owner.mu.Unlock()
}

// replay streams every event already emitted by the run, then follows new
// events until the run finishes or the connecting request is canceled.
func (r *activeRun) replay(ctx context.Context, emit func([]byte) error) error {
	cursor := 0
	for {
		r.mu.Lock()
		// Published events are private copies that nothing modifies, and the
		// slice only grows, so readers can share them. Emit callbacks must not
		// modify the bytes they receive.
		pending := r.events[cursor:]
		cursor = len(r.events)
		done := r.done
		changed := r.changed
		r.mu.Unlock()

		for _, encoded := range pending {
			if err := emit(encoded); err != nil {
				return err
			}
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}
