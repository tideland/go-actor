package actor

// Actor - Encapsulates state of type S and ensures all access is serialized.
// Actor OWNS the state, making race conditions impossible by design.
//
// This follows the Erlang/OTP process model where:
// - The actor encapsulates state (like an Erlang process)
// - State is only accessible through message passing (closures)
// - All state modifications are serialized automatically
//
// Panics in actions will crash the actor's goroutine (as they should in Go).

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Finalizer is a function called when an actor stops.
// It receives the error that caused the shutdown (if any).
// Returning an error replaces the shutdown error.
type Finalizer func(err error) error

// QueueStatus contains information about the actor's request queue.
type QueueStatus struct {
	Length   int  // Current number of queued requests
	Capacity int  // Maximum queue capacity
	IsFull   bool // Whether the queue is at capacity
}

// Actor encapsulates state of type S and processes actions sequentially.
type Actor[S any] struct {
	state    S
	requests chan *request[S]
	ctx      context.Context
	cancel   func()
	err      atomic.Pointer[error]
	status   atomic.Bool
	done     chan struct{}
	config   *Config

	// submitting is held shared while queueing a request. The actor
	// acquires it exclusively once after canceling ctx, so that afterwards
	// no request can enter the queue anymore.
	submitting sync.RWMutex

	// shutdownCtx limits the shutdown, see shutdownContext(). Only
	// used by the actor goroutine.
	shutdownCtx    context.Context
	shutdownCancel func()
}

// errActionExited signals an action which left its goroutine without
// returning, e.g. by calling runtime.Goexit().
var errActionExited = errors.New("action exited without returning")

// Errors signaling the submission of invalid parameters.
var (
	errNilAction  = errors.New("action cannot be nil")
	errNilContext = errors.New("context cannot be nil")
)

// request represents a queued action to be performed on the state
type request[S any] struct {
	ctx    context.Context
	action func(*S) error
	done   chan error
}

// Go starts a new actor with the given initial state and configuration.
// The state is fully encapsulated and can only be accessed through Do methods.
//
// Example:
//
//	type Counter struct { value int }
//	actor, err := actor.Go(Counter{}, actor.NewConfig(ctx))
func Go[S any](initialState S, cfg *Config) (*Actor[S], error) {
	if cfg == nil {
		cfg = DefaultConfig()
	}

	// Validate configuration
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	// Use a copy, later changes must not influence the running actor.
	cfgCopy := *cfg
	cfg = &cfgCopy

	ctx, cancel := context.WithCancel(cfg.Context())

	a := &Actor[S]{
		state:    initialState,
		requests: make(chan *request[S], cfg.QueueCapacity()),
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
		config:   cfg,
	}

	go a.run()
	return a, nil
}

// run is the main goroutine that processes all state modifications sequentially.
// Panics in actions will crash this goroutine and stop the actor.
func (a *Actor[S]) run() {
	defer close(a.done)
	defer a.status.Store(true)

	var finalErr error

	// Call finalizer when we exit (if configured)
	defer func() {
		if finalizer := a.config.Finalizer(); finalizer != nil {
			if err := finalizer(finalErr); err != nil {
				finalErr = err
			}
		}
		a.err.Store(&finalErr)
	}()

	// Release submitters waiting for space in the queue, however we exit.
	defer a.cancel()

	if finalErr = a.process(); finalErr == nil {
		finalErr = a.drain()
	}
	if a.shutdownCancel != nil {
		a.shutdownCancel()
	}
}

// process executes requests until the actor is stopped, then it returns nil,
// or until an asynchronous action fails, then it returns that error.
func (a *Actor[S]) process() error {
	for a.ctx.Err() == nil {
		select {
		case <-a.ctx.Done():
		case req := <-a.requests:
			if err := a.executeRequest(req); err != nil {
				return err
			}
		}
	}
	return nil
}

// drain executes the requests still queued when the actor has been stopped,
// limited by the shutdown timeout. It returns the final error of the actor.
func (a *Actor[S]) drain() error {
	ctx := a.shutdownContext()

	// The context is canceled, so submitters don't block. Once all current
	// ones are done the queue cannot grow anymore.
	a.submitting.Lock()
	pending := len(a.requests)
	a.submitting.Unlock()

	for ; pending > 0 && ctx.Err() == nil; pending-- {
		if err := a.executeRequest(<-a.requests); err != nil {
			return err
		}
	}
	// Also reported if only the last action exceeded the time.
	if ctx.Err() != nil {
		return shutdownTimeoutError(ctx)
	}
	return &ActorError{
		Op:   "run",
		Err:  a.ctx.Err(),
		Code: ErrShutdown,
	}
}

// shutdownTimeoutError creates the error for an exceeded shutdown timeout.
func shutdownTimeoutError(ctx context.Context) error {
	return &ActorError{
		Op:   "shutdown",
		Err:  ctx.Err(),
		Code: ErrTimeout,
	}
}

// shutdownContext returns the context limiting the shutdown. The time
// starts with the first call.
func (a *Actor[S]) shutdownContext() context.Context {
	if a.shutdownCtx == nil {
		a.shutdownCtx, a.shutdownCancel = context.WithTimeout(
			context.Background(), a.config.ShutdownTimeout())
	}
	return a.shutdownCtx
}

// executeRequest runs a single request.
// Returns error only if the action fails and it's an async action
// (which causes the actor to stop).
func (a *Actor[S]) executeRequest(req *request[S]) error {
	// Check if request context is done
	select {
	case <-req.ctx.Done():
		err := &ActorError{
			Op:   "execute",
			Err:  req.ctx.Err(),
			Code: ErrCanceled,
		}
		if req.done != nil {
			req.done <- err
		}
		return nil
	default:
	}

	if timeout := a.config.ActionTimeout(); timeout > 0 {
		return a.executeWithTimeout(req, timeout)
	}
	return req.finish(req.action(&a.state))
}

// executeWithTimeout runs a single request and answers it at the latest when
// the timeout expires. Actions cannot be interrupted, so the actor waits for
// an expired one before it continues. Otherwise two actions would access the
// state at the same time.
//
// When stopping, the shutdown timeout limits the waiting. If it is exceeded the
// action is abandoned, but then no other one will be executed either.
func (a *Actor[S]) executeWithTimeout(req *request[S], timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	result := make(chan error, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		result <- req.action(&a.state)
	}()

	var (
		err      error
		answered bool
		expired  = ctx.Done()
		stopped  = a.ctx.Done()
		shutdown <-chan struct{}
	)
	// finish answers the request once, later results are dropped.
	finish := func(e error) {
		if !answered {
			answered = true
			err = req.finish(e)
		}
	}
	for {
		select {
		case <-ended:
			select {
			case e := <-result:
				finish(e)
			default:
				finish(&ActorError{
					Op:   "execute",
					Err:  errActionExited,
					Code: ErrCanceled,
				})
			}
			return err
		case <-expired:
			expired = nil
			finish(&ActorError{
				Op:   "execute",
				Err:  ctx.Err(),
				Code: ErrTimeout,
			})
			if err != nil {
				// Asynchronous, so the actor has to stop.
				a.cancel()
			}
		case <-stopped:
			stopped = nil
			shutdown = a.shutdownContext().Done()
		case <-shutdown:
			finish(shutdownTimeoutError(a.shutdownContext()))
			return err
		}
	}
}

// finish sends the result of the action to the waiting caller. For
// asynchronous requests it is returned instead.
func (r *request[S]) finish(err error) error {
	if r.done != nil {
		r.done <- err
		return nil
	}
	return err
}

// submit queues a request. The operation is used for the returned error.
func (a *Actor[S]) submit(op string, req *request[S]) error {
	if req.action == nil {
		return &ActorError{
			Op:   op,
			Err:  errNilAction,
			Code: ErrInvalid,
		}
	}
	if req.ctx == nil {
		return &ActorError{
			Op:   op,
			Err:  errNilContext,
			Code: ErrInvalid,
		}
	}
	if a.IsDone() {
		return a.shutdownError(op)
	}

	a.submitting.RLock()
	defer a.submitting.RUnlock()

	// Never accept requests after a stop, they may not be drained anymore.
	if a.ctx.Err() != nil {
		return a.shutdownError(op)
	}

	select {
	case a.requests <- req:
		return nil
	case <-req.ctx.Done():
		return &ActorError{
			Op:   op,
			Err:  req.ctx.Err(),
			Code: ErrCanceled,
		}
	case <-a.ctx.Done():
		return a.shutdownError(op)
	}
}

// await waits for the result of a queued request. Requests which have not
// been executed before the end of the actor return a shutdown error, those
// whose context ends before the result is available a canceled error.
func (a *Actor[S]) await(op string, req *request[S]) error {
	select {
	case err := <-req.done:
		return err
	case <-a.done:
	case <-req.ctx.Done():
	}
	// Several may have been ready, the result takes precedence.
	select {
	case err := <-req.done:
		return err
	default:
	}
	if err := req.ctx.Err(); err != nil {
		return &ActorError{
			Op:   op,
			Err:  err,
			Code: ErrCanceled,
		}
	}
	return a.shutdownError(op)
}

// shutdownError creates the error for requests not executed due to the end
// of the actor. It contains the final error if that's already known.
func (a *Actor[S]) shutdownError(op string) error {
	err := a.Err()
	if err == nil {
		err = a.ctx.Err()
	}
	return &ActorError{
		Op:   op,
		Err:  err,
		Code: ErrShutdown,
	}
}

// Do executes an action synchronously on the encapsulated state.
// The action receives a pointer to the state and can modify it.
// This blocks until the action completes.
//
// Example:
//
//	err := actor.Do(func(s *Counter) {
//	    s.value++
//	})
func (a *Actor[S]) Do(action func(*S)) error {
	if action == nil {
		return a.DoWithError(nil)
	}
	return a.DoWithError(func(s *S) error {
		action(s)
		return nil
	})
}

// DoWithError executes an action synchronously that can return an error.
func (a *Actor[S]) DoWithError(action func(*S) error) error {
	return a.DoWithErrorContext(context.Background(), action)
}

// DoWithErrorContext executes an action synchronously with a custom context.
// If the context ends first an error is returned at once. An action still
// queued then will be skipped, but a running one cannot be interrupted and
// continues. So it may still change the state and captured variables.
func (a *Actor[S]) DoWithErrorContext(ctx context.Context, action func(*S) error) error {
	req := &request[S]{
		ctx:    ctx,
		action: action,
		done:   make(chan error, 1),
	}
	if err := a.submit("do", req); err != nil {
		return err
	}
	return a.await("do", req)
}

// DoWithErrorTimeout executes an action with a timeout. It covers queueing and
// execution, see DoWithErrorContext for the effects of exceeding it.
func (a *Actor[S]) DoWithErrorTimeout(timeout time.Duration, action func(*S) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return a.DoWithErrorContext(ctx, action)
}

// DoAsync executes an action asynchronously on the state.
// Returns immediately without waiting for the action to complete.
// If the action returns an error, the actor will stop.
//
// Example:
//
//	err := actor.DoAsync(func(s *Counter) {
//	    s.value++
//	})
func (a *Actor[S]) DoAsync(action func(*S)) error {
	if action == nil {
		return a.DoAsyncWithError(nil)
	}
	return a.DoAsyncWithError(func(s *S) error {
		action(s)
		return nil
	})
}

// DoAsyncWithError executes an action asynchronously that can return an error.
// Errors from async actions will cause the actor to stop.
func (a *Actor[S]) DoAsyncWithError(action func(*S) error) error {
	return a.DoAsyncWithErrorContext(context.Background(), action)
}

// DoAsyncWithErrorContext executes an action asynchronously with a custom context.
func (a *Actor[S]) DoAsyncWithErrorContext(ctx context.Context, action func(*S) error) error {
	return a.submit("do-async", &request[S]{
		ctx:    ctx,
		action: action,
		done:   nil, // No response channel = async
	})
}

// DoAsyncAwait queues an action asynchronously and returns an awaiter function.
// The awaiter blocks until the action completes and returns the action's error.
// The awaiter function is safe to call multiple times - it will return the same
// result each time.
//
// This is useful when you want to queue work immediately but wait for it later:
//
//	await := actor.DoAsyncAwait(func(s *Counter) {
//	    s.value++
//	})
//	// Do other work...
//	err := await() // Now wait for the action to complete
func (a *Actor[S]) DoAsyncAwait(action func(*S)) func() error {
	if action == nil {
		return a.DoAsyncAwaitWithError(nil)
	}
	return a.DoAsyncAwaitWithError(func(s *S) error {
		action(s)
		return nil
	})
}

// DoAsyncAwaitWithError queues an action that can return an error and returns an awaiter.
// The awaiter function blocks until the action completes and returns the action's error.
// The awaiter function is safe to call multiple times - it will return the same result each time.
func (a *Actor[S]) DoAsyncAwaitWithError(action func(*S) error) func() error {
	return a.DoAsyncAwaitWithErrorContext(context.Background(), action)
}

// DoAsyncAwaitWithErrorContext queues an action with a custom context and returns an awaiter.
// The awaiter function blocks until the action completes and returns the action's error.
// The awaiter function is safe to call multiple times - it will return the same result each time.
func (a *Actor[S]) DoAsyncAwaitWithErrorContext(ctx context.Context, action func(*S) error) func() error {
	req := &request[S]{
		ctx:    ctx,
		action: action,
		done:   make(chan error, 1), // Has done channel = result will be sent back
	}
	if err := a.submit("do-async-await", req); err != nil {
		return func() error { return err }
	}
	// Cache the result for multiple calls.
	return sync.OnceValue(func() error {
		return a.await("do-async-await", req)
	})
}

// Query retrieves a value from the state synchronously.
// This is a convenience method for read-only operations.
//
// Example:
//
//	value, err := actor.Query(func(s *Counter) int {
//	    return s.value
//	})
func (a *Actor[S]) Query(getter func(*S) any) (any, error) {
	if getter == nil {
		return a.Update(nil)
	}
	return a.Update(func(s *S) (any, error) {
		return getter(s), nil
	})
}

// Update modifies the state and returns a result in a single atomic operation.
// This is useful when you need to both modify state and return something.
//
// Example:
//
//	oldValue, err := actor.Update(func(s *Counter) (int, error) {
//	    old := s.value
//	    s.value++
//	    return old, nil
//	})
func (a *Actor[S]) Update(updater func(*S) (any, error)) (any, error) {
	if updater == nil {
		return nil, a.DoWithError(nil)
	}
	// Using a channel as the updater may still run after a timeout.
	results := make(chan any, 1)
	err := a.DoWithError(func(s *S) error {
		result, err := updater(s)
		results <- result
		return err
	})
	select {
	case result := <-results:
		return result, err
	default:
		return nil, err
	}
}

// Stop gracefully shuts down the actor. It returns immediately, use Done to
// wait for the end. New actions are rejected, the already queued ones are
// still executed as long as the shutdown timeout is not exceeded. Canceling
// the context of the configuration has the same effect.
//
// A running action cannot be interrupted. Without an action timeout the actor
// waits for its end, even beyond the shutdown timeout. With one the action is
// abandoned when the shutdown timeout is exceeded, but it may still be running.
func (a *Actor[S]) Stop() {
	a.cancel()
}

// Done returns a channel that is closed when the actor stops.
func (a *Actor[S]) Done() <-chan struct{} {
	return a.done
}

// IsDone returns true if the actor has stopped.
func (a *Actor[S]) IsDone() bool {
	return a.status.Load()
}

// IsRunning returns true if the actor is still running.
func (a *Actor[S]) IsRunning() bool {
	return !a.IsDone()
}

// Err returns any error that caused the actor to stop.
func (a *Actor[S]) Err() error {
	if err := a.err.Load(); err != nil {
		return *err
	}
	return nil
}

// QueueStatus returns information about the request queue.
func (a *Actor[S]) QueueStatus() QueueStatus {
	length := len(a.requests)
	capacity := cap(a.requests)
	return QueueStatus{
		Length:   length,
		Capacity: capacity,
		IsFull:   length == capacity,
	}
}

// Repeat executes an action at regular intervals until stopped.
// Returns a function that stops the repetition. Nothing is executed if the
// interval is not positive or the action is nil.
//
// Example:
//
//	stop := actor.Repeat(1*time.Second, func(s *Counter) {
//	    log.Printf("Counter value: %d", s.value)
//	})
//	defer stop()
func (a *Actor[S]) Repeat(interval time.Duration, action func(*S)) func() {
	return a.RepeatWithContext(a.ctx, interval, action)
}

// RepeatWithContext executes an action at intervals with cancellation support.
// Nothing is executed if the interval is not positive or if the context or the
// action is nil.
func (a *Actor[S]) RepeatWithContext(ctx context.Context, interval time.Duration, action func(*S)) func() {
	if ctx == nil || interval <= 0 || action == nil {
		return func() {}
	}

	ctx, cancel := context.WithCancel(ctx)

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-a.ctx.Done():
				return
			case <-ticker.C:
				_ = a.DoAsyncWithErrorContext(ctx, func(s *S) error {
					action(s)
					return nil
				})
			}
		}
	}()

	return cancel
}
