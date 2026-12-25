# Changelog

### v1.3.1 (2026-12-25)

* Documentation only: split the changelog into the sections v1.1.0, v1.2.0 and v1.3.0

### v1.3.0 (2026-12-25)

* Added the strategies `OneForAll` and `RestForOne`
* Added nested supervision, a `Supervisor` is a `Child` and has a non-blocking `Stop()`

### v1.2.0 (2026-12-25)

* Added `Supervisor` after the Erlang/OTP model: child factories, monitoring of
  normal and abnormal termination, restart policies `Permanent`, `Transient`,
  and `Temporary`, the `OneForOne` strategy, restart intensity limits (error code
  `ErrIntensity`), and ordered shutdown in reverse start order, and per-child contexts

### v1.1.0 (2026-12-24)

* Fixed callers and awaiters blocking forever when the actor ended before
  their queued action has been executed
* Fixed `Stop()` dropping queued actions, they are now executed as documented,
  limited by the shutdown timeout; the same applies to canceling the context
* Fixed concurrent state access after an action timeout, the next action now
  waits until the expired one has returned
* The shutdown timeout now also limits running actions when an action timeout is
  configured, and `Err()` always reports an exceeded shutdown timeout
* Fixed goroutines of `Repeat()` running on after a failing asynchronous action
* Stopped actors now always return the error code `ErrShutdown`
* Contexts and timeouts of callers now also work while their action is running,
  the caller returns while the action continues
* Fixed canceling the context of a running asynchronous action stopping the
  actor when an action timeout is configured
* Nil actions and contexts are now rejected with `ErrInvalid` instead of crashing
* `Repeat()` with a non-positive interval, a nil action, or a nil context now does nothing
  instead of crashing
* Changing a configuration after starting an actor doesn't influence it anymore
* `Go()` now returns an error for a zero value configuration, the queue capacity
  is limited to 16,777,216
* Added negative tests, shutdown tests, and fuzz tests

### v1.0.0 (2025-12-22)

* BREAKING: Version 1.0.0 marks the stabilization of the generic actor API
* Added `DoSync()`, `DoSyncWithError()`, and `DoSyncWithErrorContext()`
  methods for synchronous queueing with optional error handling
* Added `DoAsync()`, `DoAsyncWithError()`, and `DoAsyncWithErrorContext()`
  methods for asynchronous queueing with optional error handling
* Added `DoAsyncAwait()`, `DoAsyncAwaitWithError()`, and `DoAsyncAwaitWithErrorContext()`
  methods for async queueing with deferred synchronous waiting
* Added `Query()` and `Update()` methods for convenient state access
* Changed API to encapsulate Actor state inside the Actor and access
  only via its methods
* Added example and documentation for using actors to protect struct state,
  making methods thread-safe.
* Added comprehensive examples for documentation and tests
* Added benchmarks for key functions
* Added fuzz tests for actor actions
* Added a concurrency test to ensure race-free execution
* Updated `doc.go` and `README.md`, and `HOWTO.md` for better readability and more examples
* Addded a `Makefile`

### v0.4.0 (2025-05-23)

* Migrated to Go 1.24
* Improved error handling for Actions
* Added typed result values

### v0.3.0 (2023-04-08)

* Migrated to Go 1.19
* Added Repeat() methods for running background Actions in intervals
* Added context to individual Action calls
* Removed Action calls with timeouts
* Changed to common queue for synchronous and asynchronous Actions
* Improved handling of timeouts and cancellations via contexts
* Improved external checking if Actor is still running

### v0.2.0 (2022-05-18)

* Migrated to Go 1.18

### v0.1.0 (2021-09-01)

* Migrated from Tideland Together
