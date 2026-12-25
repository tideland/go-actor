// Tideland Go Actor
//
// Copyright (C) 2019-2025 Frank Mueller / Tideland / Germany
//
// All rights reserved. Use of this source code is governed
// by the new BSD license.

package actor

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Child is anything a Supervisor can supervise. Every *Actor[S]
// implements it.
type Child interface {
	// Stop asks the child to terminate.
	Stop()
	// Done returns a channel closed when the child has terminated.
	Done() <-chan struct{}
	// Err returns the error the child terminated with, nil for a
	// normal termination.
	Err() error
}

// ChildFactory creates a new Child. It is called for the first start and
// for every restart. The passed context belongs to this child instance and
// should be used as its context, e.g. via Config.SetContext(). It carries the
// values of the supervisor context and is canceled after the child has
// terminated or has been stopped by the supervisor. Canceling the supervisor
// context does not cancel it directly, the supervisor shuts down in order
// instead.
type ChildFactory func(ctx context.Context) (Child, error)

// Restart defines when a terminated child is restarted.
type Restart int

const (
	// Permanent children are always restarted.
	Permanent Restart = iota
	// Transient children are only restarted after an abnormal termination,
	// that is when Err() returns an error.
	Transient
	// Temporary children are never restarted.
	Temporary
)

// String implements the Stringer interface.
func (r Restart) String() string {
	switch r {
	case Permanent:
		return "permanent"
	case Transient:
		return "transient"
	case Temporary:
		return "temporary"
	default:
		return "unknown restart"
	}
}

// Strategy defines which children are restarted when one terminates.
type Strategy int

const (
	// OneForOne restarts only the terminated child.
	OneForOne Strategy = iota
	// OneForAll stops all other children in reverse start order and
	// restarts all children in start order.
	OneForAll
	// RestForOne stops the children started after the terminated one in
	// reverse start order and restarts them together with it in start order.
	RestForOne
)

// String implements the Stringer interface.
func (s Strategy) String() string {
	switch s {
	case OneForOne:
		return "one-for-one"
	case OneForAll:
		return "one-for-all"
	case RestForOne:
		return "rest-for-one"
	default:
		return "unknown strategy"
	}
}

// Defaults of the restart intensity.
const (
	defaultMaxRestarts     = 3
	defaultRestartInterval = time.Minute
)

// SupervisorOption configures a Supervisor.
type SupervisorOption func(*Supervisor)

// WithStrategy sets the restart strategy.
func WithStrategy(strategy Strategy) SupervisorOption {
	return func(s *Supervisor) {
		s.strategy = strategy
	}
}

// WithRestartIntensity limits the restarts to max within the given period.
// When exceeded the supervisor terminates all children and itself with
// an error of code ErrIntensity.
func WithRestartIntensity(max int, period time.Duration) SupervisorOption {
	return func(s *Supervisor) {
		s.maxRestarts = max
		s.period = period
	}
}

// WithSupervisorContext sets the parent context of the supervisor. Its
// cancellation shuts the supervisor down like Shutdown() with an unlimited
// context.
func WithSupervisorContext(ctx context.Context) SupervisorOption {
	return func(s *Supervisor) {
		s.parent = ctx
	}
}

type childEntry struct {
	id      string
	factory ChildFactory
	restart Restart
	child   Child
	cancel  context.CancelFunc
}

// Supervisor starts, monitors, and restarts children according to
// their restart policy, like the supervisors of Erlang/OTP.
type Supervisor struct {
	strategy    Strategy
	maxRestarts int
	period      time.Duration
	parent      context.Context

	mu       sync.Mutex
	children []*childEntry // in start order
	restarts []time.Time
	stopping bool
	err      error
	done     chan struct{}
}

// NewSupervisor creates a new supervisor without children.
func NewSupervisor(opts ...SupervisorOption) *Supervisor {
	s := &Supervisor{
		strategy:    OneForOne,
		maxRestarts: defaultMaxRestarts,
		period:      defaultRestartInterval,
		parent:      context.Background(),
		done:        make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.parent == nil {
		s.parent = context.Background()
	}
	go func() {
		// Terminate also when the parent context ends.
		select {
		case <-s.parent.Done():
			_ = s.terminate(nil, context.Background())
		case <-s.done:
		}
	}()
	return s
}

// StartChild creates a child using the factory and supervises it. The id
// has to be unique among the current children.
func (s *Supervisor) StartChild(id string, factory ChildFactory, restart Restart) error {
	const op = "start child"
	if factory == nil {
		return NewError(op, errors.New("factory cannot be nil"), ErrInvalid)
	}
	if restart < Permanent || restart > Temporary {
		return NewError(op, errors.New("unknown restart policy"), ErrInvalid)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopping {
		return NewError(op, nil, ErrShutdown)
	}
	if s.strategy < OneForOne || s.strategy > RestForOne {
		return NewError(op, errors.New("unknown strategy"), ErrInvalid)
	}
	if s.find(id) != nil {
		return NewError(op, errors.New("duplicate child id "+id), ErrInvalid)
	}
	entry := &childEntry{id: id, factory: factory, restart: restart}
	inst, err := s.create(entry)
	if err != nil {
		return NewError(op, err, ErrInvalid)
	}
	entry.child, entry.cancel = inst.child, inst.cancel
	s.children = append(s.children, entry)
	s.monitor(entry, inst.child)
	return nil
}

// StopChild stops the child and removes it from the supervision without
// restarting it.
func (s *Supervisor) StopChild(ctx context.Context, id string) error {
	const op = "stop child"
	s.mu.Lock()
	entry := s.find(id)
	if entry == nil {
		s.mu.Unlock()
		return NewError(op, errors.New("unknown child id "+id), ErrInvalid)
	}
	s.remove(entry)
	child, cancel := entry.child, entry.cancel
	s.mu.Unlock()

	defer cancel()
	return stopChild(ctx, child)
}

// Children returns the ids of the current children in start order.
func (s *Supervisor) Children() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, len(s.children))
	for i, entry := range s.children {
		ids[i] = entry.id
	}
	return ids
}

// Done returns a channel closed when the supervisor has terminated.
func (s *Supervisor) Done() <-chan struct{} {
	return s.done
}

// Stop asks the supervisor to shut down without waiting, so it can be
// supervised as a Child by another supervisor. Use Shutdown() to wait.
func (s *Supervisor) Stop() {
	go func() { _ = s.terminate(nil, context.Background()) }()
}

// Err returns the reason of the termination, nil after a regular Shutdown().
func (s *Supervisor) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Shutdown stops all children in reverse start order, each one after the
// previous has terminated. If ctx ends earlier the remaining children are
// only asked to stop and ctx.Err() is returned.
func (s *Supervisor) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.terminate(nil, ctx)
}

// find returns the entry with the id. Must be called with s.mu held.
func (s *Supervisor) find(id string) *childEntry {
	for _, entry := range s.children {
		if entry.id == id {
			return entry
		}
	}
	return nil
}

// remove drops the entry. Must be called with s.mu held.
func (s *Supervisor) remove(entry *childEntry) {
	for i, e := range s.children {
		if e == entry {
			s.children = append(s.children[:i:i], s.children[i+1:]...)
			return
		}
	}
}

// instance is a created child with its context cancel function.
type instance struct {
	child  Child
	cancel context.CancelFunc
}

// create runs the factory with a fresh context. Must be called with s.mu held.
func (s *Supervisor) create(entry *childEntry) (instance, error) {
	// Children don't get the parent cancellation directly, so that the
	// shutdown can stop them in order.
	ctx, cancel := context.WithCancel(context.WithoutCancel(s.parent))
	child, err := entry.factory(ctx)
	if err == nil && child == nil {
		err = errors.New("factory returned nil")
	}
	if err != nil {
		cancel()
		return instance{}, err
	}
	return instance{child: child, cancel: cancel}, nil
}

// monitor waits for the termination of the child instance.
func (s *Supervisor) monitor(entry *childEntry, child Child) {
	go func() {
		<-child.Done()
		s.handleExit(entry, child)
	}()
}

// handleExit applies the restart policy to a terminated child.
func (s *Supervisor) handleExit(entry *childEntry, child Child) {
	s.mu.Lock()
	// Ignore shutdowns and children removed or replaced in the meantime.
	if s.stopping || entry.child != child || s.find(entry.id) != entry {
		s.mu.Unlock()
		return
	}
	entry.cancel()
	switch {
	case entry.restart == Temporary,
		entry.restart == Transient && child.Err() == nil:
		s.remove(entry)
		s.mu.Unlock()
		return
	}

	// Restart until it works or the intensity is exceeded.
	for {
		if !s.allowRestart() {
			s.mu.Unlock()
			err := NewError("supervise", errors.New("restart intensity exceeded by child "+entry.id), ErrIntensity)
			go func() { _ = s.terminate(err, context.Background()) }()
			return
		}
		if s.restartGroup(entry) {
			s.mu.Unlock()
			return
		}
	}
}

// restartGroup stops and restarts the children affected by the
// termination of entry according to the strategy. It returns false if
// a factory failed, then no child of the group is running anymore and
// the caller may try again. Must be called with s.mu held, which also
// delays the monitors of the stopped children until they are replaced.
func (s *Supervisor) restartGroup(entry *childEntry) bool {
	group := s.children
	switch s.strategy {
	case OneForOne:
		group = []*childEntry{entry}
	case RestForOne:
		for i, e := range s.children {
			if e == entry {
				group = s.children[i:]
				break
			}
		}
	}
	group = append([]*childEntry(nil), group...)

	// Stop in reverse order, the terminated child is already done.
	for i := len(group) - 1; i >= 0; i-- {
		if e := group[i]; e != entry {
			_ = stopChild(context.Background(), e.child)
			e.cancel()
		}
	}

	// Temporary children are not restarted, so they are dropped.
	var restart []*childEntry
	for _, e := range group {
		if e.restart == Temporary {
			s.remove(e)
			continue
		}
		restart = append(restart, e)
	}

	// Start in order, all or none.
	started := make([]instance, 0, len(restart))
	for _, e := range restart {
		inst, err := s.create(e)
		if err != nil {
			for i := len(started) - 1; i >= 0; i-- {
				_ = stopChild(context.Background(), started[i].child)
				started[i].cancel()
			}
			return false
		}
		started = append(started, inst)
	}
	for i, e := range restart {
		e.child, e.cancel = started[i].child, started[i].cancel
		s.monitor(e, e.child)
	}
	return true
}

// allowRestart records a restart and reports whether it is within the
// intensity. Must be called with s.mu held.
func (s *Supervisor) allowRestart() bool {
	now := time.Now()
	kept := s.restarts[:0]
	for _, t := range s.restarts {
		if now.Sub(t) < s.period {
			kept = append(kept, t)
		}
	}
	s.restarts = append(kept, now)
	return len(s.restarts) <= s.maxRestarts
}

// terminate stops all children in reverse start order. Only the first
// caller does the work, others wait for it.
func (s *Supervisor) terminate(reason error, ctx context.Context) error {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		select {
		case <-s.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.stopping = true
	s.err = reason
	children := s.children
	s.children = nil
	s.mu.Unlock()

	var result error
	for i := len(children) - 1; i >= 0; i-- {
		err := stopChild(ctx, children[i].child)
		children[i].cancel()
		if err != nil && result == nil {
			result = err
		}
	}
	close(s.done)
	return result
}

// stopChild stops the child and waits for its termination.
func stopChild(ctx context.Context, child Child) error {
	child.Stop()
	select {
	case <-child.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
