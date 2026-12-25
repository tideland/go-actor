// Tideland Go Actor - Shutdown and Timeout Tests
//
// Copyright (C) 2019-2025 Frank Mueller / Tideland / Germany
//
// All rights reserved. Use of this source code is governed
// by the new BSD license.

package actor_test

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tideland.dev/go/asserts/verify"

	"tideland.dev/go/actor"
)

// within fails the test if f doesn't return in time.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s is hanging", what)
	}
}

// TestStopDrains verifies all queued actions are executed in order after a
// stop or a cancelation of the context, and that all awaiters are answered.
func TestStopDrains(t *testing.T) {
	for _, name := range []string{"stop", "cancel"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			final := -1
			var executed []int
			act, err := actor.Go(Counter{}, actor.NewConfig(ctx).SetFinalizer(func(err error) error {
				final = len(executed)
				return err
			}))
			verify.NoError(t, err)
			release := blockActor(t, act)
			var awaiters []func() error
			for i := range 100 {
				step := func(*Counter) { executed = append(executed, i) }
				if i%2 == 0 {
					verify.NoError(t, act.DoAsync(step))
				} else {
					awaiters = append(awaiters, act.DoAsyncAwait(step))
				}
			}
			if name == "stop" {
				act.Stop()
			} else {
				cancel()
			}
			verifyCode(t, act.DoAsync(func(*Counter) {}), "do-async", actor.ErrShutdown)
			release()

			within(t, "awaiter", func() {
				for _, await := range awaiters {
					verify.NoError(t, await())
				}
				<-act.Done()
			})
			verify.Equal(t, len(executed), 100)
			for i, got := range executed {
				verify.Equal(t, got, i)
			}
			verify.Equal(t, final, 100, "finalizer has to run after draining")
			verifyCode(t, act.Err(), "run", actor.ErrShutdown)
		})
	}
}

// TestDrainLimited verifies exceeding the shutdown timeout drops the
// remaining actions and answers their callers.
func TestDrainLimited(t *testing.T) {
	act, err := actor.Go(Counter{}, actor.DefaultConfig().SetShutdownTimeout(30*time.Millisecond))
	verify.NoError(t, err)
	release := blockActor(t, act)
	slow := act.DoAsyncAwait(func(*Counter) { time.Sleep(100 * time.Millisecond) })
	dropped := act.DoAsyncAwait(func(*Counter) { t.Error("executed after shutdown timeout") })
	act.Stop()
	release()

	within(t, "awaiter", func() {
		verify.NoError(t, slow())
		err := dropped()
		verifyCode(t, err, "do-async-await", actor.ErrShutdown)
		verify.True(t, errors.Is(err, context.DeadlineExceeded))
		<-act.Done()
	})
	verifyCode(t, act.Err(), "shutdown", actor.ErrTimeout)
}

// TestDrainFailure verifies a failing asynchronous action ends the draining.
func TestDrainFailure(t *testing.T) {
	failure := errors.New("failure")
	act, err := actor.Go(Counter{}, nil)
	verify.NoError(t, err)
	release := blockActor(t, act)
	verify.NoError(t, act.DoAsyncWithError(func(*Counter) error { return failure }))
	rest := act.DoAsyncAwait(func(*Counter) { t.Error("executed after failure") })
	act.Stop()
	release()
	within(t, "awaiter", func() {
		err := rest()
		verifyCode(t, err, "do-async-await", actor.ErrShutdown)
		verify.True(t, errors.Is(err, failure))
	})
	verify.True(t, act.Err() == failure)
}

// TestFailureReleasesSubmitters verifies callers waiting for space in the
// queue are released when an asynchronous action stops the actor.
func TestFailureReleasesSubmitters(t *testing.T) {
	act, err := actor.Go(Counter{}, actor.DefaultConfig().SetQueueCapacity(1))
	verify.NoError(t, err)
	running, release := make(chan struct{}), make(chan struct{})
	verify.NoError(t, act.DoAsyncWithError(func(*Counter) error {
		close(running)
		<-release
		return errors.New("failure")
	}))
	<-running
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			verifyCode(t, act.Do(func(*Counter) {}), "do", actor.ErrShutdown)
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	within(t, "submitter", wg.Wait)
}

// TestStopWhileSubmitting verifies each accepted action is executed exactly
// once and each rejected one never, regardless of when the stop happens.
func TestStopWhileSubmitting(t *testing.T) {
	for round := range 200 {
		executed := 0
		var accepted atomic.Int64
		act, err := actor.Go(Counter{}, actor.DefaultConfig().SetQueueCapacity(round%5+1))
		verify.NoError(t, err)
		var wg sync.WaitGroup
		for w := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					var err error
					if w%2 == 0 {
						err = act.Do(func(*Counter) { executed++ })
					} else {
						err = act.DoAsync(func(*Counter) { executed++ })
					}
					if err != nil {
						return
					}
					accepted.Add(1)
				}
			}()
		}
		time.Sleep(time.Duration(round) * time.Microsecond)
		act.Stop()
		within(t, "submitter", func() {
			wg.Wait()
			<-act.Done()
		})
		if int64(executed) != accepted.Load() {
			t.Fatalf("round %d: %d accepted, but %d executed", round, accepted.Load(), executed)
		}
	}
}

// TestTimeoutKeepsSerialization verifies the caller of an action is answered
// in time, but the next action waits for the end of the expired one.
func TestTimeoutKeepsSerialization(t *testing.T) {
	act, err := actor.Go(Counter{}, actor.DefaultConfig().SetActionTimeout(50*time.Millisecond))
	verify.NoError(t, err)
	defer act.Stop()
	release := make(chan struct{})
	within(t, "expired action", func() {
		value, err := act.Query(func(s *Counter) any {
			<-release
			s.value = 1
			return s.value
		})
		verifyCode(t, err, "execute", actor.ErrTimeout)
		verify.True(t, value == nil)
	})
	var started atomic.Bool
	next := act.DoAsyncAwait(func(s *Counter) {
		started.Store(true)
		verify.Equal(t, s.value, 1)
	})
	time.Sleep(20 * time.Millisecond)
	verify.False(t, started.Load(), "next action started too early")
	close(release)
	within(t, "next action", func() { verify.NoError(t, next()) })
}

// TestTimeoutNeverReturning verifies an action which never returns doesn't
// prevent the shutdown, and that no other action is executed beside it.
func TestTimeoutNeverReturning(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	block := func(*Counter) error { <-release; return nil }
	start := func() *actor.Actor[Counter] {
		act, err := actor.Go(Counter{}, actor.DefaultConfig().
			SetActionTimeout(10*time.Millisecond).
			SetShutdownTimeout(30*time.Millisecond))
		verify.NoError(t, err)
		return act
	}
	t.Run("sync", func(t *testing.T) {
		act := start()
		verifyCode(t, act.DoWithError(block), "execute", actor.ErrTimeout)
		next := act.DoAsyncAwait(func(*Counter) { t.Error("executed in parallel") })
		act.Stop()
		within(t, "shutdown", func() {
			verifyCode(t, next(), "do-async-await", actor.ErrShutdown)
			<-act.Done()
		})
	})
	t.Run("async", func(t *testing.T) {
		act := start()
		verify.NoError(t, act.DoAsyncWithError(block))
		within(t, "shutdown", func() { <-act.Done() })
		verifyCode(t, act.Err(), "execute", actor.ErrTimeout)
	})
}

// TestShutdownBeforeActionTimeout verifies the shutdown timeout also limits
// actions whose own, longer timeout has not expired yet.
func TestShutdownBeforeActionTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	start := func() *actor.Actor[Counter] {
		act, err := actor.Go(Counter{}, actor.DefaultConfig().
			SetActionTimeout(time.Minute).
			SetShutdownTimeout(30*time.Millisecond))
		verify.NoError(t, err)
		return act
	}
	t.Run("running", func(t *testing.T) {
		act := start()
		running := make(chan struct{})
		blocked := act.DoAsyncAwait(func(*Counter) { close(running); <-release })
		<-running
		dropped := act.DoAsyncAwait(func(*Counter) { t.Error("executed in parallel") })
		act.Stop()
		within(t, "shutdown", func() {
			verifyCode(t, blocked(), "shutdown", actor.ErrTimeout)
			verifyCode(t, dropped(), "do-async-await", actor.ErrShutdown)
			<-act.Done()
		})
		verifyCode(t, act.Err(), "shutdown", actor.ErrTimeout)
	})
	t.Run("draining", func(t *testing.T) {
		act := start()
		unblock := blockActor(t, act)
		verify.NoError(t, act.DoAsync(func(*Counter) { <-release }))
		dropped := act.DoAsyncAwait(func(*Counter) { t.Error("executed in parallel") })
		act.Stop()
		unblock()
		within(t, "shutdown", func() {
			verifyCode(t, dropped(), "do-async-await", actor.ErrShutdown)
			<-act.Done()
		})
		verifyCode(t, act.Err(), "shutdown", actor.ErrTimeout)
	})
	t.Run("ends-in-time", func(t *testing.T) {
		act, err := actor.Go(Counter{}, actor.DefaultConfig().SetActionTimeout(time.Minute))
		verify.NoError(t, err)
		unblock := blockActor(t, act)
		last := act.DoAsyncAwait(func(*Counter) {})
		act.Stop()
		unblock()
		within(t, "shutdown", func() {
			verify.NoError(t, last())
			<-act.Done()
		})
		verifyCode(t, act.Err(), "run", actor.ErrShutdown)
	})
}

// TestLastActionExceedsShutdown verifies the exceeded shutdown timeout is
// reported even if no action is left to be dropped.
func TestLastActionExceedsShutdown(t *testing.T) {
	act, err := actor.Go(Counter{}, actor.DefaultConfig().SetShutdownTimeout(10*time.Millisecond))
	verify.NoError(t, err)
	release := blockActor(t, act)
	last := act.DoAsyncAwait(func(*Counter) { time.Sleep(50 * time.Millisecond) })
	act.Stop()
	release()
	within(t, "shutdown", func() {
		verify.NoError(t, last())
		<-act.Done()
	})
	verifyCode(t, act.Err(), "shutdown", actor.ErrTimeout)
}

// TestActionExits verifies the caller gets an error if the action leaves its
// goroutine without returning, like testing.T.FailNow() does.
func TestActionExits(t *testing.T) {
	exit := func(*Counter) { runtime.Goexit() }

	act, err := actor.Go(Counter{}, nil)
	verify.NoError(t, err)
	within(t, "caller", func() { verifyCode(t, act.Do(exit), "do", actor.ErrShutdown) })

	act, err = actor.Go(Counter{}, actor.DefaultConfig().SetActionTimeout(time.Minute))
	verify.NoError(t, err)
	defer act.Stop()
	within(t, "caller", func() { verifyCode(t, act.Do(exit), "execute", actor.ErrCanceled) })
	verify.NoError(t, act.Do(func(*Counter) {}))
}

// TestFailureStopsRepeat verifies no repeat goroutines are left over when
// the actor is stopped by a failing action.
func TestFailureStopsRepeat(t *testing.T) {
	before := runtime.NumGoroutine()
	for range 50 {
		act, err := actor.Go(Counter{}, nil)
		verify.NoError(t, err)
		act.Repeat(time.Millisecond, func(*Counter) {})
		verify.NoError(t, act.DoAsyncWithError(func(*Counter) error { return errors.New("failure") }))
		<-act.Done()
	}
	for range 100 {
		if runtime.NumGoroutine() <= before+5 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("goroutines increased from %d to %d", before, runtime.NumGoroutine())
}

// TestStoppedErrorCode verifies a stopped actor with a full queue always
// returns the same error code.
func TestStoppedErrorCode(t *testing.T) {
	act, release := fullActor(t)
	defer release()
	act.Stop()
	for range 100 {
		verifyCode(t, act.DoAsync(func(*Counter) {}), "do-async", actor.ErrShutdown)
	}
}
