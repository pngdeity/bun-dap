# `bun-dap`

Standalone, single-binary Debug Adapter Protocol (DAP) server for
[Bun](https://bun.sh/). No Node.js or Bun runtime dependency required to run the
adapter itself — it drives Bun's JavaScriptCore (WebKit) Inspector Protocol
directly over `ws+unix://` (for launched processes) or `ws://` / `wss://` (for
attaching to running processes).

## Why bun-dap exists

Bun speaks the JavaScriptCore / WebKit Inspector Protocol rather than V8's
Chrome DevTools Protocol, so `vscode-js-debug` cannot drive it reliably. Bun's
official VS Code extension hosts its adapter inline inside the VS Code extension
host rather than shipping a standalone DAP binary.

`bun-dap` fills that gap for Neovim (`nvim-dap`), Helix, Zed, OpenCode, and
[`mcp-dap-router`](https://github.com/pngdeity/mcp-dap-router) as a static Go
binary (~5 MB).

## Supported capabilities

- **Launch & attach:** `BUN_INSPECT=ws+unix://` + `BUN_INSPECT_NOTIFY` (zero
  port races on Unix), auto-detection of `bun test` for `.test.*` / `.spec.*`
  files, and WebSocket attach (`url` or `host`/`port`).
- **Source maps & deferred breakpoints:** Pure-Go Source Map v3 VLQ decoder for
  Bun's inline `data:` source maps. Breakpoints set before `configurationDone`
  or before `scriptParsed` install a line-0 placeholder via
  `Debugger.setBreakpointByUrl`, bind through the source map on load, and resume
  silently.
- **Breakpoints & exceptions:** Conditional breakpoints, hit-count conditions,
  non-pausing logpoints (`{expr}` interpolation), exception breakpoint filters
  (`all`, `uncaught`, `debugger`, `assert`), and `exceptionInfo`.
- **Inspection & mutation:** `stackTrace`, `scopes`, expandable `variables`,
  `evaluate`, `setVariable` (locals and object properties), `loadedSources`, and
  virtual `source` requests (`eval` / `new Function`).
- **Clean exit:** Always sends `Ref-Event-Loop: 0` on the WebSocket upgrade so
  launched Bun processes exit cleanly instead of hanging.

## Installation

From source (Go 1.26+):

```sh
go build -trimpath -o ~/.local/bin/bun-dap ./cmd/bun-dap
bun-dap --version
```

## Usage

By default `bun-dap` speaks DAP over stdio:

```sh
bun-dap
```

To listen on a TCP socket instead:

```sh
bun-dap --listen 127.0.0.1:4711
```

### Neovim (`nvim-dap`)

```lua
local dap = require("dap")
dap.adapters.bun = {
  type = "executable",
  command = "bun-dap",
}
dap.configurations.typescript = {
  {
    type = "bun",
    request = "launch",
    name = "Launch Bun file or test",
    program = "${file}",
    cwd = "${workspaceFolder}",
  },
}
```

### Helix (`languages.toml`)

```toml
[[language]]
name = "typescript"

[language.debugger]
name = "bun-dap"
transport = "stdio"
command = "bun-dap"

[[language.debugger.templates]]
name = "launch"
request = "launch"
completion = [{ name = "program", completion = "filename" }]
args = { program = "{0}" }
```

### `mcp-dap-router`

`bun-dap` is designed to plug directly into `mcp-dap-router` over stdio as a
standalone external debug adapter alongside `gdb`, `lldb-dap`, `dlv`, `debugpy`,
`vscode-js-debug`, and `netcoredbg`.

## Architecture

`bun-dap` follows a strict **Functional Core, Imperative Shell** architecture
(see [`docs/architecture.md`](docs/architecture.md)):

- `cmd/bun-dap/` — CLI entrypoint (stdio default or `--listen <addr>`).
- `internal/protocol/` — Pure DAP and JSC Inspector data transfer types (zero
  I/O dependencies).
- `internal/core/` — Pure, deterministic session state machine, breakpoint
  placeholder lifecycle, inspection/formatting helpers, and
  `internal/core/sourcemap/` VLQ engine. Purity across `internal/core/...` and
  `internal/protocol/...` is enforced mechanically by
  `internal/core/purity_test.go`.
- `internal/shell/dapwire/` — `Content-Length` framed DAP wire codec and
  envelopes.
- `internal/shell/jsc/` — WebKit/JSC Inspector WebSocket client (`ws://`,
  `wss://`, `ws+unix://`), `BUN_INSPECT` process launcher, and Source Map v3
  data-URI/JSON codec.
- `internal/shell/adapter/` — Thin imperative shell owning locks, channels, OS
  path/symlink resolution, and RPC execution, plus live Bun end-to-end tests.
- `internal/version/` — Build-time `-ldflags` and `runtime/debug` metadata.

## Testing

```sh
go test -race -shuffle=on -count=1 ./...
```

The unit suite exercises pure core transitions and AST purity, and the
end-to-end suite in `internal/shell/adapter/e2e_test.go` exercises real `bun` on
TypeScript source-mapped breakpoints, `bun test`, conditional breakpoints and
logpoints, external WebSocket attach, exception breakpoints, and virtual
sources.

## License

Apache License 2.0. See [`LICENSE`](LICENSE).
