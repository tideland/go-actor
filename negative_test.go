// Tideland Go Actor - Negative Tests
//
// Copyright (C) 2019-2025 Frank Mueller / Tideland / Germany
//
// All rights reserved. Use of this source code is governed
// by the new BSD license.

package actor_test

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"tideland.dev/go/asserts/verify"

	"tideland.dev/go/actor"
)

// crashEnv selects the crash scenario a re-executed test binary has to run.
const crashEnv = "ACTOR_TEST_CRASH"

// verifyCode checks that err is an ActorError with the wanted operation and code.
func verifyCode(t *testing.T, err error, op string, code actor.ErrorCode) {
	t.Helper()
	var aerr *actor.ActorError
	if !errors.As(err, &aerr) {
		t.Fatalf("expected *actor.ActorError, got %T: %v", err, err)
	}
	verify.Equal(t, aerr.Op, op)
	verify.Equal(t, aerr.Code, code)
}

// blockActor occupies the actor with an action that runs until the
// returned function is called. The action is running on return.
func blockActor(t *testing.T, act *actor.Actor[Counter]) func() {
	t.Helper()
	running := make(chan struct{})
	release := make(chan struct{})
	verify.NoError(t, act.DoAsync(func(*Counter) {
		close(running)
		<-release
	}))
	<-running
	return func() { close(release) }
}

// fullActor returns an actor which is busy and has a full queue, together
// with the function releasing it.
func fullActor(t *testing.T) (*actor.Actor[Counter], func()) {
	t.Helper()
	act, err := actor.Go(Counter{}, actor.DefaultConfig().SetQueueCapacity(1))
	verify.NoError(t, err)
	release := blockActor(t, act)
	verify.NoError(t, act.DoAsync(func(*Counter) {}))
	return act, release
}

// submitters lists all ways to submit an action with an own context.
var submitters = []struct {
	op     string
	submit func(*actor.Actor[Counter], context.Context, func(*Counter) error) error
}{
	{"do", func(a *actor.Actor[Counter], ctx context.Context, f func(*Counter) error) error {
		return a.DoWithErrorContext(ctx, f)
	}},
	{"do-async", func(a *actor.Actor[Counter], ctx context.Context, f func(*Counter) error) error {
		return a.DoAsyncWithErrorContext(ctx, f)
	}},
	{"do-async-await", func(a *actor.Actor[Counter], ctx context.Context, f func(*Counter) error) error {
		return a.DoAsyncAwaitWithErrorContext(ctx, f)()
	}},
}

// TestQueueFull verifies submitting to a full queue ends with the matching
// error when the caller's context is canceled or the actor is stopped.
func TestQueueFull(t *testing.T) {
	mustNotRun := func(*Counter) error {
		t.Error("rejected action has been executed")
		return nil
	}
	for _, s := range submitters {
		t.Run(s.op+"/canceled", func(t *testing.T) {
			act, release := fullActor(t)
			verify.True(t, act.QueueStatus().IsFull)
			verify.Equal(t, act.QueueStatus().Length, 1)

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := s.submit(act, ctx, mustNotRun)
			verifyCode(t, err, s.op, actor.ErrCanceled)
			verify.True(t, errors.Is(err, context.Canceled))

			release()
			// A rejected action must not harm the actor.
			verify.NoError(t, act.Do(func(*Counter) {}))
			act.Stop()
			<-act.Done()
		})
		t.Run(s.op+"/stopped", func(t *testing.T) {
			act, release := fullActor(t)
			act.Stop()
			err := s.submit(act, context.Background(), mustNotRun)
			verifyCode(t, err, s.op, actor.ErrShutdown)
			release()
			<-act.Done()
		})
	}
}

// TestSubmitAfterStop verifies all methods report the shutdown of a
// stopped actor and don't execute their action.
func TestSubmitAfterStop(t *testing.T) {
	act, err := actor.Go(Counter{}, nil)
	verify.NoError(t, err)
	act.Stop()
	<-act.Done()

	run := func(*Counter) error {
		t.Error("action executed after stop")
		return nil
	}
	for _, s := range submitters {
		verifyCode(t, s.submit(act, context.Background(), run), s.op, actor.ErrShutdown)
	}
	verifyCode(t, act.DoWithErrorTimeout(time.Second, run), "do", actor.ErrShutdown)

	value, err := act.Query(func(*Counter) any { return 1 })
	verifyCode(t, err, "do", actor.ErrShutdown)
	verify.True(t, value == nil)
	value, err = act.Update(func(*Counter) (any, error) { return 1, nil })
	verifyCode(t, err, "do", actor.ErrShutdown)
	verify.True(t, value == nil)
}

// TestCanceledWhileQueued verifies an action is skipped if its context is
// canceled while it is waiting in the queue, and that the actor survives.
func TestCanceledWhileQueued(t *testing.T) {
	act, err := actor.Go(Counter{}, nil)
	verify.NoError(t, err)
	defer act.Stop()
	release := blockActor(t, act)

	ctx, cancel := context.WithCancel(context.Background())
	run := func(s *Counter) error {
		s.value++
		return errors.New("must not run")
	}
	await := act.DoAsyncAwaitWithErrorContext(ctx, run)
	verify.NoError(t, act.DoAsyncWithErrorContext(ctx, run))
	cancel()
	// Await while the actor is still blocked, so it cannot answer first.
	verifyCode(t, await(), "do-async-await", actor.ErrCanceled)
	release()

	value, err := act.Query(func(s *Counter) any { return s.value })
	verify.NoError(t, err)
	verify.Equal(t, value.(int), 0)
	verify.True(t, act.IsRunning())
}

// TestDoWithErrorTimeout verifies success, action error, and expiration
// while waiting in the queue.
func TestDoWithErrorTimeout(t *testing.T) {
	act, err := actor.Go(Counter{}, nil)
	verify.NoError(t, err)
	defer act.Stop()

	verify.NoError(t, act.DoWithErrorTimeout(time.Minute, func(s *Counter) error {
		s.value = 1
		return nil
	}))
	failure := errors.New("failure")
	verify.True(t, errors.Is(act.DoWithErrorTimeout(time.Minute, func(*Counter) error {
		return failure
	}), failure))

	err = act.DoWithErrorTimeout(-time.Second, func(s *Counter) error {
		s.value = 99
		return nil
	})
	verify.True(t, errors.Is(err, context.DeadlineExceeded))
	value, err := act.Query(func(s *Counter) any { return s.value })
	verify.NoError(t, err)
	verify.Equal(t, value.(int), 1)
}

// TestActionTimeoutCode verifies the error of synchronous and asynchronous
// actions exceeding the action timeout.
func TestActionTimeoutCode(t *testing.T) {
	act, err := actor.Go(Counter{}, actor.DefaultConfig().SetActionTimeout(10*time.Millisecond))
	verify.NoError(t, err)
	block := func(*Counter) { time.Sleep(50 * time.Millisecond) }

	err = act.Do(block)
	verifyCode(t, err, "execute", actor.ErrTimeout)
	verify.True(t, errors.Is(err, context.DeadlineExceeded))
	verify.True(t, act.IsRunning())

	// The failing asynchronous action stops the actor.
	verify.NoError(t, act.DoAsync(block))
	<-act.Done()
	verifyCode(t, act.Err(), "execute", actor.ErrTimeout)
}

// TestUpdateError verifies Update returns the value and the error, and
// that it neither rolls back the state nor stops the actor.
func TestUpdateError(t *testing.T) {
	act, err := actor.Go(Counter{value: 1}, nil)
	verify.NoError(t, err)
	defer act.Stop()

	failure := errors.New("failure")
	value, err := act.Update(func(s *Counter) (any, error) {
		s.value = 2
		return "partial", failure
	})
	verify.True(t, errors.Is(err, failure))
	verify.Equal(t, value.(string), "partial")
	value, err = act.Query(func(s *Counter) any { return s.value })
	verify.NoError(t, err)
	verify.Equal(t, value.(int), 2)
	verify.NoError(t, act.Err())
}

// TestAsyncErrorSkipsRest verifies no action runs after a failing
// asynchronous one.
func TestAsyncErrorSkipsRest(t *testing.T) {
	act, err := actor.Go(Counter{}, nil)
	verify.NoError(t, err)
	release := blockActor(t, act)
	failure := errors.New("failure")
	verify.NoError(t, act.DoAsyncWithError(func(*Counter) error { return failure }))
	verify.NoError(t, act.DoAsync(func(*Counter) { t.Error("executed after failure") }))
	release()
	<-act.Done()
	verify.True(t, act.Err() == failure)
	// The cause is available to later callers too.
	verify.True(t, errors.Is(act.Do(func(*Counter) {}), failure))
}

// TestFinalizerError verifies which errors the finalizer receives and how
// its result influences the final error.
func TestFinalizerError(t *testing.T) {
	cause := errors.New("cause")
	replacement := errors.New("replacement")
	for name, test := range map[string]struct{ result, want error }{
		"replaced":     {replacement, replacement},
		"nil-keeps-it": {nil, cause},
	} {
		t.Run(name, func(t *testing.T) {
			var got error
			calls := 0
			act, err := actor.Go(Counter{}, actor.DefaultConfig().SetFinalizer(func(err error) error {
				calls++
				got = err
				return test.result
			}))
			verify.NoError(t, err)
			verify.NoError(t, act.DoAsyncWithError(func(*Counter) error { return cause }))
			<-act.Done()
			act.Stop()
			verify.Equal(t, calls, 1)
			verify.True(t, got == cause)
			verify.True(t, act.Err() == test.want)
		})
	}
}

// TestCanceledConfigContext verifies an actor with an already canceled
// context stops at once.
func TestCanceledConfigContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	act, err := actor.Go(Counter{}, actor.NewConfig(ctx))
	verify.NoError(t, err)
	<-act.Done()
	verifyCode(t, act.Err(), "run", actor.ErrShutdown)
	verify.True(t, errors.Is(act.Err(), context.Canceled))
}

// TestRepeatCanceledContext verifies a repeat with an already canceled
// context never executes its action.
func TestRepeatCanceledContext(t *testing.T) {
	act, err := actor.Go(Counter{}, nil)
	verify.NoError(t, err)
	defer act.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stop := act.RepeatWithContext(ctx, time.Millisecond, func(*Counter) {
		t.Error("repeat executed with canceled context")
	})
	time.Sleep(20 * time.Millisecond)
	stop()
	stop() // Has to be safe to call twice.
	verify.NoError(t, act.Do(func(*Counter) {}))
}

// TestConfigInvalid verifies each invalid setting is reported, leaves the
// former value untouched, and prevents the start of an actor.
func TestConfigInvalid(t *testing.T) {
	var nilCtx context.Context
	for name, test := range map[string]struct {
		set  func(*actor.Config) *actor.Config
		want string
	}{
		"nil-context":      {func(c *actor.Config) *actor.Config { return c.SetContext(nilCtx) }, "context cannot be nil"},
		"zero-capacity":    {func(c *actor.Config) *actor.Config { return c.SetQueueCapacity(0) }, "queue capacity must be positive"},
		"huge-capacity":    {func(c *actor.Config) *actor.Config { return c.SetQueueCapacity(math.MaxInt) }, "queue capacity must not exceed"},
		"negative-action":  {func(c *actor.Config) *actor.Config { return c.SetActionTimeout(-1) }, "action timeout cannot be negative"},
		"zero-shutdown":    {func(c *actor.Config) *actor.Config { return c.SetShutdownTimeout(0) }, "shutdown timeout must be positive"},
		"error-is-lasting": {func(c *actor.Config) *actor.Config { return c.SetQueueCapacity(0).SetQueueCapacity(1) }, "got 0"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := test.set(actor.DefaultConfig())
			verify.ErrorContains(t, cfg.Validate(), test.want)
			verify.NotNil(t, cfg.Context())
			verify.True(t, cfg.QueueCapacity() > 0)
			verify.Equal(t, cfg.ActionTimeout(), time.Duration(0))
			verify.Equal(t, cfg.ShutdownTimeout(), 5*time.Second)
			act, err := actor.Go(Counter{}, cfg)
			verify.True(t, act == nil)
			verify.ErrorContains(t, err, test.want)
		})
	}
}

// TestConfigZeroValue verifies a configuration not created with NewConfig
// is rejected, also together with other errors.
func TestConfigZeroValue(t *testing.T) {
	act, err := actor.Go(Counter{}, &actor.Config{})
	verify.True(t, act == nil)
	verify.ErrorContains(t, err, "configuration is incomplete")

	cfg := (&actor.Config{}).SetQueueCapacity(-1)
	verify.ErrorContains(t, cfg.Error(), "configuration is incomplete")
	verify.ErrorContains(t, cfg.Error(), "queue capacity must be positive")
}

// TestConfigIsCopied verifies changes of the configuration after the start
// don't influence the actor.
func TestConfigIsCopied(t *testing.T) {
	cfg := actor.DefaultConfig()
	act, err := actor.Go(Counter{}, cfg)
	verify.NoError(t, err)
	cfg.SetActionTimeout(time.Nanosecond).SetFinalizer(func(err error) error {
		t.Error("finalizer set after start has been called")
		return err
	})
	verify.NoError(t, act.Do(func(*Counter) { time.Sleep(time.Millisecond) }))
	act.Stop()
	<-act.Done()
}

// TestNilAction verifies nil actions and contexts are rejected and don't
// harm the actor.
func TestNilAction(t *testing.T) {
	act, err := actor.Go(Counter{}, nil)
	verify.NoError(t, err)
	defer act.Stop()

	var nilCtx context.Context
	for _, s := range submitters {
		verifyCode(t, s.submit(act, context.Background(), nil), s.op, actor.ErrInvalid)
		verifyCode(t, s.submit(act, nilCtx, func(*Counter) error { return nil }), s.op, actor.ErrInvalid)
	}
	verifyCode(t, act.Do(nil), "do", actor.ErrInvalid)
	verifyCode(t, act.DoAsync(nil), "do-async", actor.ErrInvalid)
	verifyCode(t, act.DoAsyncAwait(nil)(), "do-async-await", actor.ErrInvalid)
	_, err = act.Query(nil)
	verifyCode(t, err, "do", actor.ErrInvalid)
	_, err = act.Update(nil)
	verifyCode(t, err, "do", actor.ErrInvalid)

	verify.NoError(t, act.Do(func(*Counter) {}))
}

// TestRepeatInvalid verifies invalid repeats do nothing.
func TestRepeatInvalid(t *testing.T) {
	act, err := actor.Go(Counter{}, nil)
	verify.NoError(t, err)
	defer act.Stop()
	for _, interval := range []time.Duration{0, -time.Second} {
		stop := act.Repeat(interval, func(*Counter) { t.Error("repeat executed") })
		defer stop()
	}
	stop := act.Repeat(time.Millisecond, nil)
	defer stop()
	var nilCtx context.Context
	stop = act.RepeatWithContext(nilCtx, time.Millisecond, func(*Counter) { t.Error("repeat executed") })
	defer stop()
	time.Sleep(20 * time.Millisecond)
	verify.NoError(t, act.Do(func(*Counter) {}))
}

// TestContextEndsWhileRunning verifies the caller returns when its context
// ends, while the action continues and stays serialized.
func TestContextEndsWhileRunning(t *testing.T) {
	for name, cfg := range map[string]*actor.Config{
		"plain":          actor.DefaultConfig(),
		"action-timeout": actor.DefaultConfig().SetActionTimeout(time.Minute),
	} {
		t.Run(name, func(t *testing.T) {
			act, err := actor.Go(Counter{}, cfg)
			verify.NoError(t, err)
			defer act.Stop()
			release := make(chan struct{})
			within(t, "caller", func() {
				// Cancel inside the action, so it's surely running.
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				err := act.DoWithErrorContext(ctx, func(s *Counter) error {
					cancel()
					<-release
					s.value = 1
					return nil
				})
				verifyCode(t, err, "do", actor.ErrCanceled)
				verify.True(t, errors.Is(err, context.Canceled))
			})
			close(release)
			value, err := act.Query(func(s *Counter) any { return s.value })
			verify.NoError(t, err)
			verify.Equal(t, value.(int), 1)
		})
	}
}

// TestAwaitPrefersResult verifies an available result is returned even if
// the context has been canceled or the actor stopped before awaiting it.
func TestAwaitPrefersResult(t *testing.T) {
	failure := errors.New("failure")
	for range 50 {
		act, err := actor.Go(Counter{}, nil)
		verify.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		await := act.DoAsyncAwaitWithErrorContext(ctx, func(*Counter) error { return failure })
		verify.NoError(t, act.Do(func(*Counter) {}))
		cancel()
		act.Stop()
		<-act.Done()
		verify.True(t, await() == failure)
	}
}

// TestConfigContext verifies setting the context and the fallback for nil.
func TestConfigContext(t *testing.T) {
	var nilCtx context.Context
	verify.True(t, actor.NewConfig(nilCtx).Context() == context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	act, err := actor.Go(Counter{}, actor.DefaultConfig().SetContext(ctx))
	verify.NoError(t, err)
	verify.NoError(t, act.Err())
	cancel()
	<-act.Done()
}

// TestErrorCodes verifies the texts of all codes including unknown ones.
func TestErrorCodes(t *testing.T) {
	for code, want := range map[actor.ErrorCode]string{
		actor.ErrNone:       "no error",
		actor.ErrShutdown:   "actor shutdown",
		actor.ErrTimeout:    "timeout",
		actor.ErrCanceled:   "canceled",
		actor.ErrPanic:      "panic",
		actor.ErrInvalid:    "invalid",
		actor.ErrorCode(-1): "unknown error",
		actor.ErrorCode(99): "unknown error",
	} {
		verify.Equal(t, code.String(), want)
	}
}

// TestActorError verifies formatting and unwrapping.
func TestActorError(t *testing.T) {
	cause := errors.New("cause")
	err := actor.NewError("op", cause, actor.ErrInvalid)
	verify.Equal(t, err.Error(), "actor op: cause (invalid)")
	verify.True(t, errors.Is(err, cause))

	err = actor.NewError("op", nil, actor.ErrInvalid)
	verify.Equal(t, err.Error(), "actor op: invalid")
	verify.True(t, err.Unwrap() == nil)
}

// TestResult verifies results with and without an error.
func TestResult(t *testing.T) {
	ok := actor.NewResult(42, nil)
	verify.Equal(t, ok.Value(), 42)
	verify.NoError(t, ok.Err())
	verify.True(t, ok.Ok())

	failure := errors.New("failure")
	failed := actor.NewResult("partial", failure)
	verify.Equal(t, failed.Value(), "partial")
	verify.True(t, failed.Err() == failure)
	verify.False(t, failed.Ok())
}

// runCrashing executes the calling test again in a child process with the
// crash scenario enabled. It returns the output and if the child failed.
func runCrashing(t *testing.T) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), crashEnv+"=1")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("child process timed out: %s", out)
	}
	return string(out), err != nil
}

// TestPanicIsNotRecovered verifies the documented decision that panics
// inside of actions are not recovered. They terminate the whole process.
func TestPanicIsNotRecovered(t *testing.T) {
	if os.Getenv(crashEnv) != "" {
		act, _ := actor.Go(Counter{}, nil)
		_ = act.Do(func(*Counter) { panic("ouch") })
		return
	}
	out, failed := runCrashing(t)
	verify.True(t, failed)
	verify.True(t, strings.Contains(out, "panic: ouch"), out)
}

func TestSupervisorNegative(t *testing.T) {
	ok := func(context.Context) (actor.Child, error) { return newTestChild(), nil }
	code := func(err error) actor.ErrorCode {
		var aerr *actor.ActorError
		if !errors.As(err, &aerr) {
			t.Fatalf("not an ActorError: %v", err)
		}
		return aerr.Code
	}

	sup := actor.NewSupervisor(nil, actor.WithRestartIntensity(3, time.Minute))
	if code(sup.StartChild("a", nil, actor.Permanent)) != actor.ErrInvalid {
		t.Fatal("nil factory")
	}
	if code(sup.StartChild("a", ok, actor.Restart(7))) != actor.ErrInvalid {
		t.Fatal("unknown restart")
	}
	if code(sup.StartChild("a", func(context.Context) (actor.Child, error) { return nil, nil }, actor.Permanent)) != actor.ErrInvalid {
		t.Fatal("nil child")
	}
	if code(sup.StopChild(context.Background(), "missing")) != actor.ErrInvalid {
		t.Fatal("unknown child")
	}
	if len(sup.Children()) != 0 {
		t.Fatal("failed starts must not leave children")
	}
	if err := sup.StartChild("a", ok, actor.Permanent); err != nil {
		t.Fatal(err)
	}
	if code(sup.StartChild("a", ok, actor.Permanent)) != actor.ErrInvalid {
		t.Fatal("duplicate")
	}
	if err := sup.StopChild(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := sup.StartChild("a", ok, actor.Permanent); err != nil {
		t.Fatalf("id must be reusable: %v", err)
	}

	bad := actor.NewSupervisor(actor.WithStrategy(actor.Strategy(99)))
	if code(bad.StartChild("a", ok, actor.Permanent)) != actor.ErrInvalid {
		t.Fatal("unknown strategy")
	}

	// Repeated and late shutdowns.
	//lint:ignore SA1012 nil context is tested on purpose
	if err := sup.Shutdown(nil); err != nil { //nolint:staticcheck
		t.Fatal(err)
	}
	if err := sup.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code(sup.StartChild("b", ok, actor.Permanent)) != actor.ErrShutdown {
		t.Fatal("start after shutdown")
	}
	sup.Stop()
}

func TestSupervisorNilParentContext(t *testing.T) {
	//nolint:staticcheck
	sup := actor.NewSupervisor(actor.WithSupervisorContext(nil))
	if err := sup.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}
