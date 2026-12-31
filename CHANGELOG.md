> All notable changes to this project are documented here. The format is
> [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and this project
> adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Initial standalone Go DAP server for Bun (`cmd/bun-dap`) with stdio and
  `--listen <addr>` modes.
- Pure-Go Source Map v3 VLQ decoder (`internal/sourcemap`) for Bun's inline
  data-URI source maps.
- WebKit/JSC Inspector Protocol WebSocket client (`ws://`, `wss://`,
  `ws+unix://`) sending `Ref-Event-Loop: 0`, plus `BUN_INSPECT` /
  `BUN_INSPECT_NOTIFY` launcher (`internal/jsc`).
- Full v0.1 DAP session engine (`internal/adapter`) supporting deferred
  source-mapped breakpoints, conditional/hit-count/logpoint breakpoints,
  `bun test`, exception breakpoints and `exceptionInfo`, `stackTrace`, `scopes`,
  expandable `variables`, `evaluate`, `setVariable`, stepping, `loadedSources`,
  and virtual `source` requests.
- Live end-to-end test suite exercising real Bun (`internal/adapter/e2e_test.go`).

[Unreleased]: https://github.com/pngdeity/bun-dap/compare/v0.1.0...HEAD
