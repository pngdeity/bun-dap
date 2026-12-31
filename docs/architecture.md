# Architecture

`bun-dap` is structured around a strict **Functional Core, Imperative Shell**
split modeled on [`mcp-dap-router`](https://github.com/pngdeity/mcp-dap-router).
Every state transition, coordinate translation, breakpoint lifecycle rule, and
formatting decision lives in a pure Go package with zero I/O, zero locks, and
zero JSON decoding. All side effects live behind thin shell packages.

## Package boundaries

| Layer           | Package                   | Responsibility                                                                                                                                                                                                                 |
| --------------- | ------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Protocol DTOs   | `internal/protocol`       | Pure DAP and JSC Inspector structs with zero imports.                                                                                                                                                                          |
| Functional Core | `internal/core`           | Deterministic session `State`, breakpoint/placeholder planning, pause/frame/variable epochs, expression & output formatting.                                                                                                   |
| Functional Core | `internal/core/sourcemap` | Pure Source Map v3 VLQ decoder and forward/reverse lookup indices (`New`, `Original`, `Generated`).                                                                                                                            |
| Shell (Wire)    | `internal/shell/dapwire`  | `Content-Length` framing, sequence counters, and DAP request/response/event envelopes.                                                                                                                                         |
| Shell (JSC)     | `internal/shell/jsc`      | WebKit/JSC Inspector WebSocket client (`Ref-Event-Loop: 0`), `BUN_INSPECT` / `BUN_INSPECT_NOTIFY` launcher, and data-URI/JSON map codec.                                                                                       |
| Shell (Adapter) | `internal/shell/adapter`  | Mutex-guarded session shell: JSON unmarshaling, OS path/symlink normalization, non-blocking event queue (`evMu`/`evQueue`/`evNotify` with bounded console backlog), JSC RPC execution, DAP event emission, and live E2E tests. |

## Mechanical purity gate

`internal/core/purity_test.go` recursively walks `internal/core/...` and
`internal/protocol/...`, parses every non-test Go file's imports, and fails the
test if any file imports forbidden packages (`encoding/json`, `context`, `net`,
`net/http`, `net/url`, `os`, `os/exec`, `os/signal`, `syscall`, `io`, `io/fs`,
`bufio`, `sync`, `sync/atomic`, `time`, `crypto/rand`, `math/rand`, `log`,
`log/slog`, `slog`, `reflect`, `unsafe`, `path/filepath`, `runtime`), any
`/internal/shell` package, or `github.com/coder/websocket`. It fails if zero
files are checked so it cannot pass vacuously.

## Explicit session state

All session state resides explicitly inside `core.State`:

- **Client config & lifecycle:** `lineOffset`, `colOffset`, `clientConnected`,
  `configDone`, `isLaunch`, `stopOnEntry`, `stoppedOnce`, `noDebug`, `paused`,
  `cwd`, `excFilters`.
- **Monotonic allocators & epochs:** `nextBPID`, `nextSourceRef`, `nextFrameID`,
  `nextVarRef`, and `pauseEpoch`. ID counters never rewind; `pauseEpoch`
  advances on both `ApplyPaused` and `ClearPausedState`.
- **Script registry:** `scriptsByID`, `scriptsByPath` (canonical path plus
  shell-resolved symlink aliases), and `scriptsByRef` (including virtual scripts
  allocated lazily when `ApplyPaused` encounters an unseen `scriptId`).
- **Breakpoints & placeholders:** `desiredBPs`, `bpByID`, `boundBPByJSCID`,
  `placeholderByPath`, and `placeholderByJSCID`.
- **Paused inspection state:** `frames`, `frameByID`, `varByRef`, and
  `lastException` (cleared atomically on resume/step).

No raw `*desiredBP` pointers escape `core.State`. Plans carry integer `BPID`
values, and `RecordBreakpointBound` checks `bpByID` before updating state so a
late RPC response for a superseded breakpoint returns `ok = false` and the
shell removes the orphaned JSC breakpoint.

## Deferred-breakpoint placeholder tombstone invariant

Bun often parses and finishes small scripts faster than an asynchronous
`Debugger.scriptParsed` -> `Debugger.setBreakpoint` round-trip. For any
unloaded file path with desired breakpoints, `bun-dap` installs a line-0
placeholder via `Debugger.setBreakpointByUrl`.

When `OnScriptParsed` (or `PlanSetBreakpoints` clearing breakpoints) removes an
obsolete placeholder, it deletes the entry from `placeholderByPath` **while
leaving `placeholderByJSCID` intact as a tombstone**. If Bun already hit line 0
before `Debugger.removeBreakpoint` arrived, `BeginPlaceholderPause` still
recognizes that `breakpointId` as a placeholder, binds pending breakpoints, and
lets `ShouldResumeAfterPlaceholder` silently resume execution unless a real
non-logpoint breakpoint sits at that generated line.
