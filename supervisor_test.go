// Tideland Go Actor
//
// Copyright (C) 2019-2025 Frank Mueller / Tideland / Germany
//
// All rights reserved. Use of this source code is governed
// by the new BSD license.

package actor_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tideland.dev/go/actor"
)

type testChild struct {
	done chan struct{}
	err  error
	once sync.Once
}

func newTestChild() *testChild { return &testChild{done: make(chan struct{})} }

func (c *testChild) Stop()                 { c.end(nil) }
func (c *testChild) Done() <-chan struct{} { return c.done }
func (c *testChild) Err() error            { return c.err }
func (c *testChild) isClosed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}
func (c *testChild) end(err error) {
	c.once.Do(func() { c.err = err; close(c.done) })
}

// tracker is a factory recording created children.
type tracker struct {
	mu       sync.Mutex
	children []*testChild
}

func (t *tracker) factory(ctx context.Context) (actor.Child, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := newTestChild()
	t.children = append(t.children, c)
	return c, nil
}

func (t *tracker) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.children)
}

func (t *tracker) last() *testChild {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.children[len(t.children)-1]
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSupervisorRestartPolicies(t *testing.T) {
	sup := actor.NewSupervisor(actor.WithRestartIntensity(100, time.Minute))
	defer func() { _ = sup.Shutdown(context.Background()) }()

	perm, trans, temp := &tracker{}, &tracker{}, &tracker{}
	for _, c := range []struct {
		id string
		tr *tracker
		r  actor.Restart
	}{{"perm", perm, actor.Permanent}, {"trans", trans, actor.Transient}, {"temp", temp, actor.Temporary}} {
		if err := sup.StartChild(c.id, c.tr.factory, c.r); err != nil {
			t.Fatal(err)
		}
	}

	// Normal termination.
	perm.last().end(nil)
	trans.last().end(nil)
	temp.last().end(nil)
	waitFor(t, func() bool { return perm.count() == 2 })
	waitFor(t, func() bool { return len(sup.Children()) == 1 })
	if trans.count() != 1 || temp.count() != 1 {
		t.Fatal("transient and temporary must not restart after normal exit")
	}

	// Abnormal termination.
	if err := sup.StartChild("temp", temp.factory, actor.Temporary); err != nil {
		t.Fatal(err)
	}
	perm.last().end(errors.New("boom"))
	temp.last().end(errors.New("boom"))
	waitFor(t, func() bool { return perm.count() == 3 })
	waitFor(t, func() bool { return len(sup.Children()) == 1 })
	if temp.count() != 2 {
		t.Fatal("temporary must never restart")
	}
}

func TestSupervisorTransientRestartsAfterError(t *testing.T) {
	sup := actor.NewSupervisor()
	defer func() { _ = sup.Shutdown(context.Background()) }()
	tr := &tracker{}
	if err := sup.StartChild("t", tr.factory, actor.Transient); err != nil {
		t.Fatal(err)
	}
	tr.last().end(errors.New("boom"))
	waitFor(t, func() bool { return tr.count() == 2 })
}

func TestSupervisorIntensity(t *testing.T) {
	sup := actor.NewSupervisor(actor.WithRestartIntensity(2, time.Minute))
	a, b := &tracker{}, &tracker{}
	_ = sup.StartChild("a", a.factory, actor.Permanent)
	_ = sup.StartChild("b", b.factory, actor.Permanent)

	for i := 0; i < 3; i++ {
		n := i + 1
		waitFor(t, func() bool { return a.count() == n })
		a.last().end(errors.New("boom"))
	}
	select {
	case <-sup.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not terminate")
	}
	var aerr *actor.ActorError
	if !errors.As(sup.Err(), &aerr) || aerr.Code != actor.ErrIntensity {
		t.Fatalf("unexpected error %v", sup.Err())
	}
	if !b.last().isClosed() {
		t.Fatal("sibling not stopped")
	}
	if err := sup.StartChild("c", a.factory, actor.Permanent); err == nil {
		t.Fatal("start after termination must fail")
	}
}

func TestSupervisorOrderedShutdown(t *testing.T) {
	sup := actor.NewSupervisor()
	var mu sync.Mutex
	var order []string
	for _, id := range []string{"a", "b", "c"} {
		id := id
		_ = sup.StartChild(id, func(ctx context.Context) (actor.Child, error) {
			return &orderChild{testChild: newTestChild(), stop: func() {
				mu.Lock()
				order = append(order, id)
				mu.Unlock()
			}}, nil
		}, actor.Permanent)
	}
	if err := sup.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := order[0] + order[1] + order[2]; got != "cba" {
		t.Fatalf("order %q", got)
	}
	if err := sup.Err(); err != nil {
		t.Fatal(err)
	}
}

type orderChild struct {
	*testChild
	stop func()
}

func (c *orderChild) Stop() { c.stop(); c.testChild.Stop() }

func TestSupervisorShutdownTimeout(t *testing.T) {
	sup := actor.NewSupervisor()
	_ = sup.StartChild("stuck", func(ctx context.Context) (actor.Child, error) {
		return &stuckChild{testChild: newTestChild()}, nil
	}, actor.Permanent)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := sup.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

type stuckChild struct{ *testChild }

func (c *stuckChild) Stop() {}

func TestSupervisorInvalidAndActors(t *testing.T) {
	sup := actor.NewSupervisor()
	defer func() { _ = sup.Shutdown(context.Background()) }()
	tr := &tracker{}
	if err := sup.StartChild("x", nil, actor.Permanent); err == nil {
		t.Fatal("nil factory")
	}
	_ = sup.StartChild("x", tr.factory, actor.Permanent)
	if err := sup.StartChild("x", tr.factory, actor.Permanent); err == nil {
		t.Fatal("duplicate id")
	}
	if err := sup.StartChild("y", func(context.Context) (actor.Child, error) {
		return nil, errors.New("no")
	}, actor.Permanent); err == nil {
		t.Fatal("factory error")
	}

	// Real actors are restarted after a failing asynchronous action.
	var mu sync.Mutex
	var actors []*actor.Actor[int]
	_ = sup.StartChild("actor", func(ctx context.Context) (actor.Child, error) {
		a, err := actor.Go(0, actor.NewConfig(ctx))
		mu.Lock()
		actors = append(actors, a)
		mu.Unlock()
		return a, err
	}, actor.Permanent)
	mu.Lock()
	first := actors[0]
	mu.Unlock()
	_ = first.DoAsyncWithError(func(*int) error { return errors.New("boom") })
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(actors) == 2
	})
}

func TestSupervisorContexts(t *testing.T) {
	type key struct{}
	parent, cancelParent := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
	defer cancelParent()
	sup := actor.NewSupervisor(actor.WithSupervisorContext(parent))

	// Child contexts carry values and are canceled in shutdown order.
	ctxs := map[string]context.Context{}
	var mu sync.Mutex
	var early bool
	for _, id := range []string{"a", "b"} {
		id := id
		_ = sup.StartChild(id, func(ctx context.Context) (actor.Child, error) {
			mu.Lock()
			ctxs[id] = ctx
			mu.Unlock()
			return &orderChild{testChild: newTestChild(), stop: func() {
				mu.Lock()
				defer mu.Unlock()
				// "b" stops first, "a" must still be alive then.
				if id == "b" && ctxs["a"].Err() != nil {
					early = true
				}
			}}, nil
		}, actor.Permanent)
	}
	if ctxs["a"].Value(key{}) != "v" {
		t.Fatal("context values not passed")
	}

	cancelParent()
	select {
	case <-sup.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("parent cancellation did not terminate supervisor")
	}
	mu.Lock()
	defer mu.Unlock()
	if early {
		t.Fatal("child context canceled before its turn")
	}
	for id, ctx := range ctxs {
		if ctx.Err() == nil {
			t.Fatalf("context of %s not canceled", id)
		}
	}
}

func TestSupervisorRestartCancelsOldContext(t *testing.T) {
	sup := actor.NewSupervisor()
	defer func() { _ = sup.Shutdown(context.Background()) }()
	var mu sync.Mutex
	var ctxs []context.Context
	var children []*testChild
	_ = sup.StartChild("x", func(ctx context.Context) (actor.Child, error) {
		c := newTestChild()
		mu.Lock()
		ctxs, children = append(ctxs, ctx), append(children, c)
		mu.Unlock()
		return c, nil
	}, actor.Permanent)
	children[0].end(errors.New("boom"))
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(ctxs) == 2 })
	if ctxs[0].Err() == nil || ctxs[1].Err() != nil {
		t.Fatal("only the old instance context must be canceled")
	}
}

// startOrder starts the named trackers with the policy and returns them.
func startAll(t *testing.T, sup *actor.Supervisor, restart actor.Restart, ids ...string) map[string]*tracker {
	t.Helper()
	trs := map[string]*tracker{}
	for _, id := range ids {
		tr := &tracker{}
		trs[id] = tr
		if err := sup.StartChild(id, tr.factory, restart); err != nil {
			t.Fatal(err)
		}
	}
	return trs
}

func TestSupervisorOneForAll(t *testing.T) {
	sup := actor.NewSupervisor(actor.WithStrategy(actor.OneForAll), actor.WithRestartIntensity(100, time.Minute))
	defer func() { _ = sup.Shutdown(context.Background()) }()
	trs := startAll(t, sup, actor.Permanent, "a", "b", "c")
	old := map[string]*testChild{"a": trs["a"].last(), "b": trs["b"].last(), "c": trs["c"].last()}

	trs["b"].last().end(errors.New("boom"))
	for _, id := range []string{"a", "b", "c"} {
		tr := trs[id]
		waitFor(t, func() bool { return tr.count() == 2 })
	}
	if !old["a"].isClosed() || !old["c"].isClosed() {
		t.Fatal("siblings not stopped")
	}
	if got := sup.Children(); len(got) != 3 || got[0] != "a" || got[2] != "c" {
		t.Fatalf("children %v", got)
	}
}

func TestSupervisorRestForOne(t *testing.T) {
	sup := actor.NewSupervisor(actor.WithStrategy(actor.RestForOne), actor.WithRestartIntensity(100, time.Minute))
	defer func() { _ = sup.Shutdown(context.Background()) }()
	trs := startAll(t, sup, actor.Permanent, "a", "b", "c")

	trs["b"].last().end(errors.New("boom"))
	waitFor(t, func() bool { return trs["b"].count() == 2 && trs["c"].count() == 2 })
	if trs["a"].count() != 1 {
		t.Fatal("older child must not be restarted")
	}
}

func TestSupervisorGroupStopsInReverseOrderAndStartsInOrder(t *testing.T) {
	sup := actor.NewSupervisor(actor.WithStrategy(actor.OneForAll))
	defer func() { _ = sup.Shutdown(context.Background()) }()
	var mu sync.Mutex
	var log []string
	var first *testChild
	for _, id := range []string{"a", "b", "c"} {
		id := id
		_ = sup.StartChild(id, func(ctx context.Context) (actor.Child, error) {
			mu.Lock()
			log = append(log, "start "+id)
			mu.Unlock()
			c := &orderChild{testChild: newTestChild(), stop: func() {
				mu.Lock()
				log = append(log, "stop "+id)
				mu.Unlock()
			}}
			if id == "a" && first == nil {
				first = c.testChild
			}
			return c, nil
		}, actor.Permanent)
	}
	mu.Lock()
	log = nil
	mu.Unlock()
	first.end(errors.New("boom"))
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(log) == 5 })
	mu.Lock()
	defer mu.Unlock()
	want := []string{"stop c", "stop b", "start a", "start b", "start c"}
	for i := range want {
		if log[i] != want[i] {
			t.Fatalf("got %v, want %v", log, want)
		}
	}
}

func TestSupervisorGroupDropsTemporaryAndRetriesFactoryFailure(t *testing.T) {
	sup := actor.NewSupervisor(actor.WithStrategy(actor.OneForAll), actor.WithRestartIntensity(5, time.Minute))
	defer func() { _ = sup.Shutdown(context.Background()) }()
	a := &tracker{}
	temp := &tracker{}
	var calls atomic.Int32
	flaky := &tracker{}
	_ = sup.StartChild("a", a.factory, actor.Permanent)
	_ = sup.StartChild("temp", temp.factory, actor.Temporary)
	_ = sup.StartChild("flaky", func(ctx context.Context) (actor.Child, error) {
		if calls.Add(1) == 2 { // first restart attempt fails
			return nil, errors.New("not yet")
		}
		return flaky.factory(ctx)
	}, actor.Permanent)

	a.last().end(errors.New("boom"))
	waitFor(t, func() bool { return a.count() == 3 && flaky.count() == 2 })
	if temp.count() != 1 {
		t.Fatal("temporary child must not be restarted")
	}
	if got := sup.Children(); len(got) != 2 || got[1] != "flaky" {
		t.Fatalf("children %v", got)
	}
	// The instance started by the failed attempt was stopped again.
	if !a.children[1].isClosed() || a.children[2].isClosed() {
		t.Fatal("orphan of the failed attempt must be stopped")
	}
}

func TestSupervisorIntensityWithGroupStrategy(t *testing.T) {
	sup := actor.NewSupervisor(actor.WithStrategy(actor.OneForAll), actor.WithRestartIntensity(1, time.Minute))
	trs := startAll(t, sup, actor.Permanent, "a", "b")
	trs["a"].last().end(errors.New("boom"))
	waitFor(t, func() bool { return trs["a"].count() == 2 })
	trs["b"].last().end(errors.New("boom"))
	select {
	case <-sup.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor must terminate")
	}
	if !trs["a"].last().isClosed() {
		t.Fatal("children must be stopped")
	}
}

func newSub(parent context.Context, tr *tracker, opts ...actor.SupervisorOption) (actor.Child, error) {
	opts = append(opts, actor.WithSupervisorContext(parent))
	sub := actor.NewSupervisor(opts...)
	if err := sub.StartChild("leaf", tr.factory, actor.Permanent); err != nil {
		return nil, err
	}
	return sub, nil
}

func TestSupervisorNestedShutdown(t *testing.T) {
	root := actor.NewSupervisor()
	leaf := &tracker{}
	var sub *actor.Supervisor
	err := root.StartChild("sub", func(ctx context.Context) (actor.Child, error) {
		c, err := newSub(ctx, leaf)
		sub, _ = c.(*actor.Supervisor)
		return c, err
	}, actor.Permanent)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.Done():
	default:
		t.Fatal("sub supervisor not terminated")
	}
	if !leaf.last().isClosed() {
		t.Fatal("leaf not stopped")
	}
}

func TestSupervisorNestedEscalation(t *testing.T) {
	root := actor.NewSupervisor(actor.WithRestartIntensity(10, time.Minute))
	defer func() { _ = root.Shutdown(context.Background()) }()
	leaf := &tracker{}
	var mu sync.Mutex
	var subs []*actor.Supervisor
	_ = root.StartChild("sub", func(ctx context.Context) (actor.Child, error) {
		c, err := newSub(ctx, leaf, actor.WithRestartIntensity(1, time.Minute))
		mu.Lock()
		subs = append(subs, c.(*actor.Supervisor))
		mu.Unlock()
		return c, err
	}, actor.Permanent)

	// Two failures exceed the intensity of the sub supervisor, the root
	// then replaces it by a new one.
	leaf.last().end(errors.New("boom"))
	waitFor(t, func() bool { return leaf.count() == 2 })
	leaf.last().end(errors.New("boom"))
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(subs) == 2 })
	<-subs[0].Done()
	var aerr *actor.ActorError
	if !errors.As(subs[0].Err(), &aerr) || aerr.Code != actor.ErrIntensity {
		t.Fatalf("unexpected error %v", subs[0].Err())
	}
	if subs[1].Err() != nil {
		t.Fatal("new sub supervisor must run")
	}
}

func TestSupervisorStopIsNonBlocking(t *testing.T) {
	sub := actor.NewSupervisor()
	_ = sub.StartChild("stuck", func(context.Context) (actor.Child, error) {
		return &stuckChild{testChild: newTestChild()}, nil
	}, actor.Permanent)
	finished := make(chan struct{})
	go func() { sub.Stop(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("Stop() blocked")
	}
}

func TestSupervisorStrategyString(t *testing.T) {
	for s, want := range map[actor.Strategy]string{
		actor.OneForOne: "one-for-one", actor.OneForAll: "one-for-all",
		actor.RestForOne: "rest-for-one", actor.Strategy(42): "unknown strategy",
	} {
		if s.String() != want {
			t.Fatalf("%d: got %q", int(s), s.String())
		}
	}
	for r, want := range map[actor.Restart]string{
		actor.Permanent: "permanent", actor.Transient: "transient",
		actor.Temporary: "temporary", actor.Restart(9): "unknown restart",
	} {
		if r.String() != want {
			t.Fatalf("%d: got %q", int(r), r.String())
		}
	}
	if actor.ErrIntensity.String() == "unknown error" {
		t.Fatal("missing error string")
	}
}
