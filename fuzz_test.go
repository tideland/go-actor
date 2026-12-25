// Tideland Go Actor - Fuzz Tests
//
// Copyright (C) 2019-2025 Frank Mueller / Tideland / Germany
//
// All rights reserved. Use of this source code is governed
// by the new BSD license.

package actor_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tideland.dev/go/actor"
)

// FuzzActions interprets the input as a sequence of operations and compares
// the actor with a simple sequential model.
func FuzzActions(f *testing.F) {
	f.Add([]byte{}, uint8(0))
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7}, uint8(1))
	f.Add([]byte{1, 9, 17, 25, 4, 1, 1, 7, 5}, uint8(255))

	f.Fuzz(func(t *testing.T, ops []byte, capacity uint8) {
		if len(ops) > 1024 {
			ops = ops[:1024]
		}
		cfg := actor.DefaultConfig().SetQueueCapacity(int(capacity) + 1)
		act, err := actor.Go([]byte(nil), cfg)
		if err != nil {
			t.Fatal(err)
		}
		failure := errors.New("failure")
		canceled, cancel := context.WithCancel(context.Background())
		cancel()

		var model []byte
		var awaiters []func() error

		for i, op := range ops {
			add := func(s *[]byte) { *s = append(*s, op) }
			fail := func(s *[]byte) error { add(s); return failure }
			var err, want error
			switch op % 8 {
			case 0:
				err = act.Do(add)
				model = append(model, op)
			case 1:
				err = act.DoAsync(add)
				model = append(model, op)
			case 2:
				err, want = act.DoWithError(fail), failure
				model = append(model, op)
			case 3:
				awaiters = append(awaiters, act.DoAsyncAwait(add))
				model = append(model, op)
			case 4:
				var got any
				got, err = act.Query(func(s *[]byte) any { return string(*s) })
				if err == nil && got.(string) != string(model) {
					t.Fatalf("op %d: state is %v, want %v", i, got, model)
				}
			case 5:
				var got any
				got, err = act.Update(func(s *[]byte) (any, error) { add(s); return len(*s), nil })
				model = append(model, op)
				if err == nil && got.(int) != len(model) {
					t.Fatalf("op %d: length is %v, want %d", i, got, len(model))
				}
			case 6:
				// Has never to change the state.
				err, want = act.DoWithErrorContext(canceled, fail), context.Canceled
			case 7:
				if len(awaiters) > 0 {
					err = awaiters[int(op)%len(awaiters)]()
				}
			}
			if !errors.Is(err, want) {
				t.Fatalf("op %d (%d): error is %v, want %v", i, op%8, err, want)
			}
		}
		for _, await := range awaiters {
			if err := await(); err != nil {
				t.Fatal(err)
			}
		}
		got, err := act.Query(func(s *[]byte) any { return string(*s) })
		if err != nil || got.(string) != string(model) {
			t.Fatalf("final state is %v (%v), want %v", got, err, model)
		}

		// A failing asynchronous action stops the actor with that error.
		if err := act.DoAsyncWithError(failWith(failure)); err != nil {
			t.Fatal(err)
		}
		<-act.Done()
		if act.Err() != failure || act.IsRunning() {
			t.Fatalf("stopped with %v, want %v", act.Err(), failure)
		}
	})
}

// failWith returns an action only returning the given error.
func failWith(err error) func(*[]byte) error {
	return func(*[]byte) error { return err }
}

// FuzzConcurrentActions verifies no action gets lost or is executed twice
// when many goroutines share an actor.
func FuzzConcurrentActions(f *testing.F) {
	f.Add(uint8(1), uint8(1), uint8(1))
	f.Add(uint8(16), uint8(50), uint8(1))
	f.Add(uint8(7), uint8(99), uint8(255))

	f.Fuzz(func(t *testing.T, workers, actions, capacity uint8) {
		n := int(workers%32) + 1
		cfg := actor.DefaultConfig().SetQueueCapacity(int(capacity) + 1)
		// The slice makes unserialized access visible to the race detector.
		act, err := actor.Go(make([]int, n), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer act.Stop()

		var wg sync.WaitGroup
		for w := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range int(actions) {
					// Each worker's actions have to stay in order.
					step := func(s *[]int) {
						if (*s)[w] != i {
							t.Errorf("worker %d: action %d after %d", w, i, (*s)[w])
						}
						(*s)[w]++
					}
					var err error
					if i%2 == 0 {
						err = act.DoAsync(step)
					} else {
						err = act.Do(step)
					}
					if err != nil {
						t.Errorf("worker %d: %v", w, err)
					}
				}
			}()
		}
		wg.Wait()
		if err := act.Do(func(s *[]int) {
			for w, count := range *s {
				if count != int(actions) {
					t.Errorf("worker %d: %d actions executed, want %d", w, count, actions)
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// FuzzConfig verifies exactly the invalid values are rejected and never
// stored in the configuration.
func FuzzConfig(f *testing.F) {
	f.Add(1, int64(0), int64(1))
	f.Add(0, int64(-1), int64(0))
	f.Add(1<<24, int64(0), int64(1))
	f.Add(1<<24+1, int64(0), int64(1))
	f.Add(-1, int64(time.Second), int64(-1))

	f.Fuzz(func(t *testing.T, capacity int, action, shutdown int64) {
		cfg := actor.DefaultConfig().
			SetQueueCapacity(capacity).
			SetActionTimeout(time.Duration(action)).
			SetShutdownTimeout(time.Duration(shutdown))

		valid := capacity > 0 && capacity <= 1<<24 && action >= 0 && shutdown > 0
		if err := cfg.Validate(); (err == nil) != valid {
			t.Fatalf("validation returned %v, valid is %v", err, valid)
		}
		if cfg.QueueCapacity() <= 0 || cfg.ActionTimeout() < 0 || cfg.ShutdownTimeout() <= 0 {
			t.Fatal("invalid value has been stored")
		}
		if valid && capacity > 4096 {
			return // Don't allocate huge queues.
		}
		act, err := actor.Go(0, cfg)
		if (err == nil) != valid || (act != nil) != valid {
			t.Fatalf("start returned %v, valid is %v", err, valid)
		}
		if act != nil {
			if got := act.QueueStatus().Capacity; got != capacity {
				t.Errorf("capacity is %d, want %d", got, capacity)
			}
			act.Stop()
			<-act.Done()
		}
	})
}

// FuzzActorError verifies formatting and unwrapping of any content.
func FuzzActorError(f *testing.F) {
	f.Add("do", "failure", 1, true)
	f.Add("", "", -1, false)
	f.Add("%s%d", "%v\x00", 99, true)

	f.Fuzz(func(t *testing.T, op, text string, code int, wrap bool) {
		var cause error
		if wrap {
			cause = errors.New(text)
		}
		err := actor.NewError(op, cause, actor.ErrorCode(code))
		got := err.Error()
		if !strings.HasPrefix(got, "actor "+op+": ") || !strings.Contains(got, err.Code.String()) {
			t.Errorf("invalid error text %q", got)
		}
		if wrap && !strings.Contains(got, text) {
			t.Errorf("error text %q misses cause %q", got, text)
		}
		if err.Unwrap() != cause {
			t.Error("cause has not been unwrapped")
		}
	})
}

// FuzzSupervisor interprets the input as operations on a supervisor with
// random strategy and checks that it never deadlocks, never panics, and
// always shuts down with all children stopped.
func FuzzSupervisor(f *testing.F) {
	f.Add([]byte{}, uint8(0))
	f.Add([]byte{0, 1, 2, 3, 8, 9, 10, 16, 17}, uint8(1))
	f.Add([]byte{0, 8, 16, 24, 1, 9, 2, 10, 3, 11, 12, 13}, uint8(2))

	f.Fuzz(func(t *testing.T, ops []byte, strategy uint8) {
		if len(ops) > 256 {
			ops = ops[:256]
		}
		sup := actor.NewSupervisor(
			actor.WithStrategy(actor.Strategy(strategy%3)),
			actor.WithRestartIntensity(int(strategy)%8+1, time.Minute),
		)
		var mu sync.Mutex
		var all []*testChild
		factory := func(context.Context) (actor.Child, error) {
			c := newTestChild()
			mu.Lock()
			all = append(all, c)
			mu.Unlock()
			return c, nil
		}
		ids := []string{"a", "b", "c", "d"}

		for _, op := range ops {
			id := ids[int(op>>2)%len(ids)]
			switch op % 4 {
			case 0:
				_ = sup.StartChild(id, factory, actor.Restart(op>>4%3))
			case 1:
				mu.Lock()
				if len(all) > 0 {
					all[int(op)%len(all)].end(errors.New("boom"))
				}
				mu.Unlock()
			case 2:
				mu.Lock()
				if len(all) > 0 {
					all[int(op)%len(all)].end(nil)
				}
				mu.Unlock()
			case 3:
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_ = sup.StopChild(ctx, id)
				cancel()
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := sup.Shutdown(ctx); err != nil {
			t.Fatalf("shutdown: %v", err)
		}
		<-sup.Done()
		if n := len(sup.Children()); n != 0 {
			t.Fatalf("%d children left", n)
		}
		mu.Lock()
		defer mu.Unlock()
		for i, c := range all {
			if !c.isClosed() {
				t.Fatalf("child %d still running", i)
			}
		}
	})
}
