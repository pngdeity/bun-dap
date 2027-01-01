> All notable changes to this project are documented here. The format is
> [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and this project
> adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.1.0] - 2027-01-01

### Added

- Standalone Go DAP server for Bun (`cmd/bun-dap`) with stdio and
  `--listen <addr>` modes.
- Functional Core, Imperative Shell layout (`internal/protocol`,
  `internal/core`, `internal/core/sourcemap`, `internal/shell/{dapwire,jsc,adapter}`)
  with AST-enforced purity test (`internal/core/purity_test.go`).
- Pure-Go Source Map v3 VLQ decoder (`internal/core/sourcemap`) for Bun's
  inline data-URI source maps.
- WebKit/JSC Inspector Protocol WebSocket client (`ws://`, `wss://`,
  `ws+unix://`) sending `Ref-Event-Loop: 0`, plus `BUN_INSPECT` /
  `BUN_INSPECT_NOTIFY` launcher (`internal/shell/jsc`).
- DAP session engine (`internal/shell/adapter`) supporting deferred
  source-mapped breakpoints, conditional/hit-count/logpoint breakpoints,
  `bun test`, exception breakpoints and `exceptionInfo`, `stackTrace`, `scopes`,
  expandable `variables`, `evaluate`, `setVariable`, stepping, `loadedSources`,
  and virtual `source` requests.
- Live end-to-end test suite exercising real Bun
  (`internal/shell/adapter/e2e_test.go`) and release packaging workflow for
  `linux`/`darwin` × `amd64`/`arm64` tarballs + `SHA256SUMS`.

### Fixed

- Non-blocking `evMu`/`evQueue`/`evNotify` event queue capping unread
  `Console.messageAdded` bursts at `512` while never dropping `Debugger.*`
  events; flush `disconnect`/`terminate` responses before closing the DAP
  connection.
- Handle WebSocket EOF gracefully on `continue`/`step` when Bun exits cleanly
  immediately after `Debugger.resume`.
- Default exception filter to `["debugger"]` and enable `DebuggerStatements` on
  `stopOnEntry` so Bun's `?break=1` entry pause is always honored.
- Format safe JS integers (`|n| <= 2^53 - 1`) without scientific notation in
  `core.FormatRemoteObject` (e.g. `2100301872` instead of `2.100301872e+09`),
  preferring JSC's `description` when present.

[Unreleased]: https://github.com/pngdeity/bun-dap/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/pngdeity/bun-dap/releases/tag/v0.1.0
