package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pngdeity/bun-dap/internal/protocol"
	"github.com/pngdeity/bun-dap/internal/shell/dapwire"
)

type dapTestClient struct {
	t      *testing.T
	conn   *dapwire.Conn
	ctx    context.Context
	cancel context.CancelFunc
	done   chan error

	mu     sync.Mutex
	seq    int
	resps  chan dapwire.Response
	events chan dapwire.Event
	allEv  []dapwire.Event
}

func startTestSession(t *testing.T) *dapTestClient {
	t.Helper()
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun not found on PATH")
	}

	serverConn, clientConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)

	sess := New(serverConn)
	done := make(chan error, 1)
	go func() {
		done <- sess.Serve(ctx)
	}()

	tc := &dapTestClient{
		t:      t,
		conn:   dapwire.NewConn(clientConn),
		ctx:    ctx,
		cancel: cancel,
		done:   done,
		resps:  make(chan dapwire.Response, 64),
		events: make(chan dapwire.Event, 256),
	}

	go tc.readLoop()
	t.Cleanup(func() {
		cancel()
		_ = clientConn.Close()
		_ = serverConn.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})
	return tc
}

func (tc *dapTestClient) readLoop() {
	for {
		raw, err := tc.conn.ReadRaw()
		if err != nil {
			return
		}
		var base dapwire.BaseMessage
		if err := json.Unmarshal(raw, &base); err != nil {
			continue
		}
		switch base.Type {
		case "response":
			var r struct {
				dapwire.BaseMessage
				RequestSeq int             `json:"request_seq"`
				Success    bool            `json:"success"`
				Command    string          `json:"command"`
				Message    string          `json:"message,omitempty"`
				Body       json.RawMessage `json:"body,omitempty"`
			}
			if json.Unmarshal(raw, &r) == nil {
				tc.resps <- dapwire.Response{
					BaseMessage: r.BaseMessage,
					RequestSeq:  r.RequestSeq,
					Success:     r.Success,
					Command:     r.Command,
					Message:     r.Message,
					Body:        r.Body,
				}
			}
		case "event":
			var ev struct {
				dapwire.BaseMessage
				Event string          `json:"event"`
				Body  json.RawMessage `json:"body,omitempty"`
			}
			if json.Unmarshal(raw, &ev) == nil {
				parsed := dapwire.Event{
					BaseMessage: ev.BaseMessage,
					Event:       ev.Event,
					Body:        ev.Body,
				}
				tc.mu.Lock()
				tc.allEv = append(tc.allEv, parsed)
				tc.mu.Unlock()
				select {
				case tc.events <- parsed:
				default:
				}
			}
		}
	}
}

func (tc *dapTestClient) request(cmd string, args any) dapwire.Response {
	tc.t.Helper()
	tc.mu.Lock()
	tc.seq++
	seq := tc.seq
	tc.mu.Unlock()

	var rawArgs json.RawMessage
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			tc.t.Fatalf("marshal %s args: %v", cmd, err)
		}
		rawArgs = b
	}
	req := dapwire.Request{
		BaseMessage: dapwire.BaseMessage{Seq: seq, Type: "request"},
		Command:     cmd,
		Arguments:   rawArgs,
	}
	if err := tc.conn.WriteJSON(req); err != nil {
		tc.t.Fatalf("send %s: %v", cmd, err)
	}
	for {
		select {
		case r := <-tc.resps:
			if r.RequestSeq == seq {
				if !r.Success {
					tc.t.Fatalf("%s failed: %s", cmd, r.Message)
				}
				return r
			}
		case <-tc.ctx.Done():
			tc.t.Fatalf("timed out waiting for %s response", cmd)
		}
	}
}

func (tc *dapTestClient) waitEvent(name string) dapwire.Event {
	tc.t.Helper()
	for {
		select {
		case ev := <-tc.events:
			if ev.Event == name {
				return ev
			}
		case <-tc.ctx.Done():
			tc.mu.Lock()
			evs := append([]dapwire.Event(nil), tc.allEv...)
			tc.mu.Unlock()
			for _, e := range evs {
				b, _ := e.Body.(json.RawMessage)
				tc.t.Logf("event %s: %s", e.Event, string(b))
			}
			tc.t.Fatalf("timed out waiting for event %q", name)
		}
	}
}

func decodeBody[T any](t *testing.T, raw any) T {
	t.Helper()
	b, ok := raw.(json.RawMessage)
	if !ok {
		t.Fatalf("expected json.RawMessage body, got %T", raw)
	}
	var out T
	if len(b) > 0 {
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("unmarshal body: %v (%s)", err, string(b))
		}
	}
	return out
}

func TestE2ELaunchTypeScriptSourceMaps(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "app.ts")
	src := `interface Pair {
  a: number;
  b: number;
}

type Label = {
  tag: string;
  pair: Pair;
};

function compute(x: number): number {
  let acc: number = x * 2;
  const info: Label = { tag: "sum", pair: { a: x, b: acc } };
  const total: number = acc + info.pair.a;
  return total;
}

const out = compute(5);
console.log("OUT=" + out);
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	tc := startTestSession(t)
	tc.request("initialize", protocol.InitializeArguments{ClientID: "bun-dap-test"})
	tc.waitEvent("initialized")

	tc.request("launch", protocol.LaunchArguments{
		Program: script,
		Cwd:     dir,
	})
	bpResp := tc.request("setBreakpoints", protocol.SetBreakpointsArguments{
		Source:      protocol.Source{Path: script},
		Breakpoints: []protocol.SourceBreakpoint{{Line: 14}},
	})
	bpBody := decodeBody[protocol.SetBreakpointsResponseBody](t, bpResp.Body)
	if len(bpBody.Breakpoints) != 1 {
		t.Fatalf("expected 1 breakpoint, got %+v", bpBody.Breakpoints)
	}

	tc.request("configurationDone", nil)
	stopped := decodeBody[protocol.StoppedEventBody](t, tc.waitEvent("stopped").Body)
	if stopped.Reason != "breakpoint" {
		t.Fatalf("stop reason = %q, want breakpoint", stopped.Reason)
	}

	st := decodeBody[protocol.StackTraceResponseBody](t, tc.request("stackTrace", protocol.StackTraceArguments{ThreadID: 1}).Body)
	if len(st.StackFrames) == 0 {
		t.Fatal("expected at least 1 stack frame")
	}
	top := st.StackFrames[0]
	if top.Source == nil || top.Source.Path != script {
		t.Fatalf("top frame source = %+v, want %s", top.Source, script)
	}
	if top.Line != 14 {
		t.Fatalf("top frame line = %d, want 14 (original TS line)", top.Line)
	}

	scopes := decodeBody[protocol.ScopesResponseBody](t, tc.request("scopes", protocol.ScopesArguments{FrameID: top.ID}).Body)
	if len(scopes.Scopes) == 0 {
		t.Fatal("expected at least one scope")
	}
	localRef := scopes.Scopes[0].VariablesReference
	vars := decodeBody[protocol.VariablesResponseBody](t, tc.request("variables", protocol.VariablesArguments{VariablesReference: localRef}).Body)
	var infoRef int
	foundAcc := false
	for _, v := range vars.Variables {
		if v.Name == "acc" && v.Value == "10" {
			foundAcc = true
		}
		if v.Name == "info" {
			infoRef = v.VariablesReference
		}
	}
	if !foundAcc {
		t.Fatalf("did not find acc=10 in variables: %+v", vars.Variables)
	}
	if infoRef == 0 {
		t.Fatalf("expected info to be expandable: %+v", vars.Variables)
	}
	nested := decodeBody[protocol.VariablesResponseBody](t, tc.request("variables", protocol.VariablesArguments{VariablesReference: infoRef}).Body)
	if len(nested.Variables) == 0 {
		t.Fatal("expected nested properties on info")
	}

	setRes := decodeBody[protocol.SetVariableResponseBody](t, tc.request("setVariable", protocol.SetVariableArguments{
		VariablesReference: localRef,
		Name:               "acc",
		Value:              "20",
	}).Body)
	if setRes.Value != "20" {
		t.Fatalf("setVariable returned %q, want 20", setRes.Value)
	}

	evalRes := decodeBody[protocol.EvaluateResponseBody](t, tc.request("evaluate", protocol.EvaluateArguments{
		Expression: "acc + info.pair.a",
		FrameID:    top.ID,
	}).Body)
	if evalRes.Result != "25" {
		t.Fatalf("evaluate returned %q, want 25", evalRes.Result)
	}

	tc.request("next", nil)
	_ = decodeBody[protocol.StoppedEventBody](t, tc.waitEvent("stopped").Body)

	tc.request("continue", nil)
	exited := decodeBody[protocol.ExitedEventBody](t, tc.waitEvent("exited").Body)
	if exited.ExitCode != 0 {
		t.Fatalf("exitCode = %d, want 0", exited.ExitCode)
	}

	tc.mu.Lock()
	var outputs strings.Builder
	for _, ev := range tc.allEv {
		if ev.Event == "output" {
			ob := decodeBody[protocol.OutputEventBody](t, ev.Body)
			outputs.WriteString(ob.Output)
		}
	}
	tc.mu.Unlock()
	if !strings.Contains(outputs.String(), "OUT=25") {
		t.Fatalf("expected stdout OUT=25 after setVariable, got:\n%s", outputs.String())
	}
}

func TestE2ELaunchBunTest(t *testing.T) {
	dir := t.TempDir()
	testFile := filepath.Join(dir, "math.test.ts")
	src := `import { expect, test } from "bun:test";

test("adds numbers", () => {
  const a: number = 2;
  const b: number = 40;
  const sum = a + b;
  expect(sum).toBe(42);
});
`
	if err := os.WriteFile(testFile, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	tc := startTestSession(t)
	tc.request("initialize", protocol.InitializeArguments{ClientID: "bun-dap-test"})
	tc.waitEvent("initialized")

	tc.request("launch", protocol.LaunchArguments{
		Program: testFile,
		Cwd:     dir,
	})
	tc.request("setBreakpoints", protocol.SetBreakpointsArguments{
		Source:      protocol.Source{Path: testFile},
		Breakpoints: []protocol.SourceBreakpoint{{Line: 6}},
	})
	tc.request("configurationDone", nil)

	stopped := decodeBody[protocol.StoppedEventBody](t, tc.waitEvent("stopped").Body)
	if stopped.Reason != "breakpoint" {
		t.Fatalf("stop reason = %q, want breakpoint", stopped.Reason)
	}
	st := decodeBody[protocol.StackTraceResponseBody](t, tc.request("stackTrace", protocol.StackTraceArguments{ThreadID: 1}).Body)
	ev := decodeBody[protocol.EvaluateResponseBody](t, tc.request("evaluate", protocol.EvaluateArguments{
		Expression: "a + b",
		FrameID:    st.StackFrames[0].ID,
	}).Body)
	if ev.Result != "42" {
		t.Fatalf("evaluate = %q, want 42", ev.Result)
	}
	tc.request("continue", nil)
	exited := decodeBody[protocol.ExitedEventBody](t, tc.waitEvent("exited").Body)
	if exited.ExitCode != 0 {
		t.Fatalf("bun test exitCode = %d, want 0", exited.ExitCode)
	}
}

func TestE2EConditionalAndLogpoint(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "loop.ts")
	src := `let total = 0;
for (let i = 0; i < 10; i++) {
  total += i;
  console.log("step");
}
console.log("DONE=" + total);
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	tc := startTestSession(t)
	tc.request("initialize", protocol.InitializeArguments{ClientID: "bun-dap-test"})
	tc.waitEvent("initialized")

	tc.request("launch", protocol.LaunchArguments{
		Program: script,
		Cwd:     dir,
	})
	tc.request("setBreakpoints", protocol.SetBreakpointsArguments{
		Source: protocol.Source{Path: script},
		Breakpoints: []protocol.SourceBreakpoint{
			{Line: 3, LogMessage: "LOG_I={i}"},
			{Line: 4, Condition: "i === 7"},
		},
	})
	tc.request("configurationDone", nil)

	stopped := decodeBody[protocol.StoppedEventBody](t, tc.waitEvent("stopped").Body)
	if stopped.Reason != "breakpoint" {
		t.Fatalf("stop reason = %q, want breakpoint", stopped.Reason)
	}
	st := decodeBody[protocol.StackTraceResponseBody](t, tc.request("stackTrace", protocol.StackTraceArguments{ThreadID: 1}).Body)
	ev := decodeBody[protocol.EvaluateResponseBody](t, tc.request("evaluate", protocol.EvaluateArguments{
		Expression: "i",
		FrameID:    st.StackFrames[0].ID,
	}).Body)
	if ev.Result != "7" {
		t.Fatalf("expected conditional break at i=7, got %q", ev.Result)
	}

	tc.request("continue", nil)
	exited := decodeBody[protocol.ExitedEventBody](t, tc.waitEvent("exited").Body)
	if exited.ExitCode != 0 {
		t.Fatalf("exitCode = %d, want 0", exited.ExitCode)
	}

	tc.mu.Lock()
	var outputs strings.Builder
	for _, e := range tc.allEv {
		if e.Event == "output" {
			ob := decodeBody[protocol.OutputEventBody](t, e.Body)
			outputs.WriteString(ob.Output)
		}
	}
	tc.mu.Unlock()
	if !strings.Contains(outputs.String(), "LOG_I=0") || !strings.Contains(outputs.String(), "LOG_I=7") {
		t.Fatalf("expected logpoint outputs LOG_I=0..7, got:\n%s", outputs.String())
	}
}

func TestE2EAttachWebSocket(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun not found on PATH")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "attach.ts")
	src := `const answer = 99;
console.log("ANSWER=" + answer);
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bun", "--inspect-wait=127.0.0.1:0", script)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	wsRe := regexp.MustCompile(`ws://127\.0\.0\.1:\d+/\S*`)
	var wsURL string
	sc := bufio.NewScanner(stderr)
	for sc.Scan() {
		if m := wsRe.FindString(sc.Text()); m != "" {
			wsURL = m
			break
		}
	}
	if wsURL == "" {
		t.Fatal("did not find ws:// inspector URL from bun stderr")
	}

	tc := startTestSession(t)
	tc.request("initialize", protocol.InitializeArguments{ClientID: "bun-dap-test"})
	tc.waitEvent("initialized")

	tc.request("attach", protocol.AttachArguments{URL: wsURL})
	tc.request("setBreakpoints", protocol.SetBreakpointsArguments{
		Source:      protocol.Source{Path: script},
		Breakpoints: []protocol.SourceBreakpoint{{Line: 2}},
	})
	tc.request("configurationDone", nil)

	stopped := decodeBody[protocol.StoppedEventBody](t, tc.waitEvent("stopped").Body)
	if stopped.Reason != "breakpoint" {
		t.Fatalf("stop reason = %q, want breakpoint", stopped.Reason)
	}
	st := decodeBody[protocol.StackTraceResponseBody](t, tc.request("stackTrace", protocol.StackTraceArguments{ThreadID: 1}).Body)
	ev := decodeBody[protocol.EvaluateResponseBody](t, tc.request("evaluate", protocol.EvaluateArguments{
		Expression: "answer",
		FrameID:    st.StackFrames[0].ID,
	}).Body)
	if ev.Result != "99" {
		t.Fatalf("evaluate answer = %q, want 99", ev.Result)
	}
	tc.request("continue", nil)
	term := false
	tc.request("disconnect", protocol.DisconnectArguments{TerminateDebuggee: &term})
}

func TestE2EExceptionBreakpoints(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "boom.ts")
	src := `function explode(): never {
  throw new Error("boom-from-bun");
}
explode();
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	tc := startTestSession(t)
	tc.request("initialize", protocol.InitializeArguments{ClientID: "bun-dap-test"})
	tc.waitEvent("initialized")

	tc.request("launch", protocol.LaunchArguments{
		Program: script,
		Cwd:     dir,
	})
	tc.request("setExceptionBreakpoints", protocol.SetExceptionBreakpointsArguments{
		Filters: []string{"uncaught"},
	})
	tc.request("configurationDone", nil)

	stopped := decodeBody[protocol.StoppedEventBody](t, tc.waitEvent("stopped").Body)
	if stopped.Reason != "exception" {
		t.Fatalf("stop reason = %q, want exception", stopped.Reason)
	}
	info := decodeBody[protocol.ExceptionInfoResponseBody](t, tc.request("exceptionInfo", protocol.ExceptionInfoArguments{ThreadID: 1}).Body)
	if !strings.Contains(info.Description, "boom-from-bun") {
		t.Fatalf("unexpected exceptionInfo: %+v", info)
	}
	tc.request("terminate", nil)
}

func TestE2EVirtualSource(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "eval.ts")
	src := `const fn = new Function("x", "debugger; return x * 3;");
console.log("RES=" + fn(7));
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	tc := startTestSession(t)
	tc.request("initialize", protocol.InitializeArguments{ClientID: "bun-dap-test"})
	tc.waitEvent("initialized")

	tc.request("launch", protocol.LaunchArguments{
		Program: script,
		Cwd:     dir,
	})
	tc.request("setExceptionBreakpoints", protocol.SetExceptionBreakpointsArguments{
		Filters: []string{"debugger"},
	})
	tc.request("configurationDone", nil)

	_ = decodeBody[protocol.StoppedEventBody](t, tc.waitEvent("stopped").Body)
	st := decodeBody[protocol.StackTraceResponseBody](t, tc.request("stackTrace", protocol.StackTraceArguments{ThreadID: 1}).Body)
	if len(st.StackFrames) == 0 || st.StackFrames[0].Source == nil {
		t.Fatalf("expected virtual frame source, got %+v", st.StackFrames)
	}
	ref := st.StackFrames[0].Source.SourceReference
	if ref <= 0 {
		t.Fatalf("expected sourceReference > 0 for new Function, got %+v", st.StackFrames[0].Source)
	}
	srcResp := decodeBody[protocol.SourceResponseBody](t, tc.request("source", protocol.SourceArguments{SourceReference: ref}).Body)
	if !strings.Contains(srcResp.Content, "return x * 3") {
		t.Fatalf("unexpected virtual source content: %q", srcResp.Content)
	}
	tc.request("continue", nil)
	exited := decodeBody[protocol.ExitedEventBody](t, tc.waitEvent("exited").Body)
	if exited.ExitCode != 0 {
		t.Fatalf("exitCode = %d, want 0", exited.ExitCode)
	}
}

func TestE2EStopOnEntry(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "entry.ts")
	src := `const x = 1;
console.log("ENTRY=" + x);
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	tc := startTestSession(t)
	tc.request("initialize", protocol.InitializeArguments{ClientID: "bun-dap-test"})
	tc.waitEvent("initialized")

	// Intentionally do NOT call setExceptionBreakpoints before configurationDone.
	tc.request("launch", protocol.LaunchArguments{
		Program:     script,
		Cwd:         dir,
		StopOnEntry: true,
	})
	tc.request("configurationDone", nil)

	stopped := decodeBody[protocol.StoppedEventBody](t, tc.waitEvent("stopped").Body)
	if stopped.Reason != "entry" {
		t.Fatalf("stop reason = %q, want entry", stopped.Reason)
	}
	tc.request("continue", nil)
	exited := decodeBody[protocol.ExitedEventBody](t, tc.waitEvent("exited").Body)
	if exited.ExitCode != 0 {
		t.Fatalf("exitCode = %d, want 0", exited.ExitCode)
	}
}
