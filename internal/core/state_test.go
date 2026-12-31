package core

import (
	"strings"
	"testing"

	"github.com/pngdeity/bun-dap/internal/core/sourcemap"
	"github.com/pngdeity/bun-dap/internal/protocol"
)

func boolPtr(v bool) *bool { return &v }

func TestPureHelpers(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"1", 0},
		{"5", 4},
		{">= 8", 7},
		{"== 3", 2},
	}
	for _, tc := range cases {
		if got := ParseHitCondition(tc.in); got != tc.want {
			t.Fatalf("ParseHitCondition(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	gotLog := BuildLogExpression("iter={i} total={a + b} `raw` $1")
	wantLog := "console.log(`iter=${i} total=${a + b} \\`raw\\` \\$1`)"
	if gotLog != wantLog {
		t.Fatalf("BuildLogExpression = %q, want %q", gotLog, wantLog)
	}

	if got := FormatRemoteObject(protocol.JSRemoteObject{Type: "undefined"}); got != "undefined" {
		t.Fatalf("got %q", got)
	}
	if got := FormatRemoteObject(protocol.JSRemoteObject{Type: "object", Subtype: "null"}); got != "null" {
		t.Fatalf("got %q", got)
	}
	if got := FormatRemoteObject(protocol.JSRemoteObject{Type: "string", Value: "hi"}); got != `"hi"` {
		t.Fatalf("got %q", got)
	}
	if got := FormatRemoteObject(protocol.JSRemoteObject{Type: "number", Value: float64(42)}); got != "42" {
		t.Fatalf("got %q", got)
	}

	ev, ok := FormatConsoleMessage(protocol.JSConsoleMessage{
		Level: "error",
		Parameters: []protocol.JSRemoteObject{
			{Type: "string", Value: "oops"},
			{Type: "number", Value: 7},
		},
	})
	if !ok || ev.Category != "stderr" || ev.Output != "\"oops\" 7\n" {
		t.Fatalf("unexpected console event: %+v ok=%v", ev, ok)
	}
	if _, ok := FormatConsoleMessage(protocol.JSConsoleMessage{}); ok {
		t.Fatal("expected empty console message to be skipped")
	}

	if got := MapStopReason("debuggerStatement", true); got != "entry" {
		t.Fatalf("got %q, want entry", got)
	}
	if got := MapStopReason("debuggerStatement", false); got != "pause" {
		t.Fatalf("got %q, want pause", got)
	}
	if got := MapStopReason("other", false); got != "step" {
		t.Fatalf("got %q, want step", got)
	}
}

func TestInitializeCoordinateOffsets(t *testing.T) {
	s := NewState()
	caps := s.Initialize(protocol.InitializeArguments{
		LinesStartAt1:   boolPtr(false),
		ColumnsStartAt1: boolPtr(false),
	})
	if !caps.SupportsConfigurationDoneRequest || !caps.SupportsLogPoints {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	s.SetConnected(true)
	s.OnScriptParsed("s1", "/app.js", "/app.js", nil, nil)
	plan := s.PlanSetBreakpoints("/app.js", 0, []protocol.SourceBreakpoint{{Line: 3, Column: 5}})
	if len(plan.Binds) != 1 || plan.Binds[0].GenLine0 != 3 || plan.Binds[0].GenCol0 != 5 {
		t.Fatalf("expected 0-based coordinates, got %+v", plan.Binds)
	}
	ev, ok := s.RecordBreakpointBound(plan.Binds[0].BPID, "s1", "jsc-1", 3, 5)
	if !ok || ev.Breakpoint.Line != 3 || ev.Breakpoint.Column != 5 {
		t.Fatalf("unexpected bound event: %+v ok=%v", ev, ok)
	}

	// Default 1-based offsets restore +1 translation.
	s.Initialize(protocol.InitializeArguments{})
	resp := s.BuildSetBreakpointsResponse("/app.js", protocol.Source{Path: "/app.js"})
	if resp.Breakpoints[0].Line != 4 || resp.Breakpoints[0].Column != 6 {
		t.Fatalf("expected 1-based response coordinates, got %+v", resp.Breakpoints[0])
	}
}

func TestDeferredBreakpointsAndPlaceholderTombstoneRace(t *testing.T) {
	s := NewState()
	s.Initialize(protocol.InitializeArguments{})
	if err := s.BeginLaunch(protocol.LaunchArguments{Program: "/app.ts", Cwd: "/"}); err != nil {
		t.Fatal(err)
	}
	s.SetConnected(true)
	s.SetExceptionBreakpoints([]string{"uncaught"})

	// Pre-configurationDone deferred breakpoint installs a placeholder.
	setPlan := s.PlanSetBreakpoints("/app.ts", 0, []protocol.SourceBreakpoint{{Line: 5}})
	if setPlan.InstallPlaceholderPath != "/app.ts" {
		t.Fatalf("expected placeholder install, got %+v", setPlan)
	}
	s.RecordPlaceholderInstalled("/app.ts", "ph-1")

	cfgPlan := s.PlanConfigurationDone()
	if !cfgPlan.BreakpointsActive || !cfgPlan.ApplyExceptionFilters || cfgPlan.ExceptionFilters.State != "uncaught" {
		t.Fatalf("unexpected configDone plan: %+v", cfgPlan)
	}
	if len(cfgPlan.PlaceholdersToInstall) != 0 {
		t.Fatalf("expected no duplicate placeholder install, got %+v", cfgPlan.PlaceholdersToInstall)
	}

	// Map original line 4 (DAP 5) to generated line 2 (VLQ: A=0, A=0, I=4, A=0).
	sm, err := sourcemap.New([]string{"/app.ts"}, ";;AAIA")
	if err != nil {
		t.Fatal(err)
	}
	parsedPlan := s.OnScriptParsed("s1", "/app.ts", "/app.ts", nil, sm)
	if len(parsedPlan.PendingBinds) != 1 || parsedPlan.PendingBinds[0].GenLine0 != 2 {
		t.Fatalf("expected pending bind at genLine0=2, got %+v", parsedPlan.PendingBinds)
	}
	if len(parsedPlan.PlaceholdersToRemove) != 1 || parsedPlan.PlaceholdersToRemove[0] != "ph-1" {
		t.Fatalf("expected placeholder removal ph-1, got %+v", parsedPlan.PlaceholdersToRemove)
	}
	if s.HasPlaceholder("/app.ts") {
		t.Fatal("expected placeholderByPath to be cleared")
	}

	// Tombstone race: Bun hit ph-1 BEFORE removeBreakpoint reached it.
	// BeginPlaceholderPause MUST still recognize ph-1!
	phPlan := s.BeginPlaceholderPause(protocol.JSPausedEvent{
		Reason:       "breakpoint",
		BreakpointID: "ph-1",
		CallFrames: []protocol.JSCallFrame{
			{CallFrameID: "cf1", Location: protocol.JSLocation{ScriptID: "s1", LineNumber: 0}},
		},
	})
	if !phPlan.IsPlaceholder || phPlan.PlaceholderPath != "/app.ts" {
		t.Fatalf("tombstone placeholder not recognized: %+v", phPlan)
	}
	if !s.ShouldResumeAfterPlaceholder("/app.ts", "s1", 0) {
		t.Fatal("expected silent resume when no real BP sits at line 0")
	}
	if s.stoppedOnce {
		t.Fatal("placeholder pause must not mark stoppedOnce")
	}
}

func TestPlaceholderPauseWithRealBreakpointAndLogpointAtLine0(t *testing.T) {
	// Real breakpoint on line 0 must NOT resume silently.
	s := NewState()
	s.Initialize(protocol.InitializeArguments{})
	s.SetConnected(true)
	setPlan := s.PlanSetBreakpoints("/a.js", 0, []protocol.SourceBreakpoint{{Line: 1}})
	s.RecordPlaceholderInstalled(setPlan.InstallPlaceholderPath, "ph-1")

	phPlan := s.BeginPlaceholderPause(protocol.JSPausedEvent{
		Reason:       "breakpoint",
		BreakpointID: "ph-1",
		CallFrames: []protocol.JSCallFrame{
			{CallFrameID: "cf1", Location: protocol.JSLocation{ScriptID: "s1", LineNumber: 0}},
		},
	})
	s.OnScriptParsed("s1", "/a.js", "/a.js", nil, nil)
	if !phPlan.IsPlaceholder {
		t.Fatal("expected placeholder pause")
	}
	rebind := s.PlanRebindPending()
	if len(rebind) != 1 {
		t.Fatalf("expected 1 pending bind, got %+v", rebind)
	}
	if _, ok := s.RecordBreakpointBound(rebind[0].BPID, "s1", "bp-real", 0, 0); !ok {
		t.Fatal("expected RecordBreakpointBound ok")
	}
	if s.ShouldResumeAfterPlaceholder("/a.js", "s1", 0) {
		t.Fatal("expected pause on real breakpoint at line 0")
	}
	stopped := s.ApplyPaused(protocol.JSPausedEvent{
		Reason:       "breakpoint",
		BreakpointID: "bp-real",
		CallFrames:   []protocol.JSCallFrame{{CallFrameID: "cf1", Location: protocol.JSLocation{ScriptID: "s1", LineNumber: 0}}},
	})
	if stopped.Reason != "breakpoint" || len(stopped.HitBreakpointIDs) != 1 || stopped.HitBreakpointIDs[0] != rebind[0].BPID {
		t.Fatalf("unexpected stopped event: %+v", stopped)
	}

	// Logpoint on line 0 MUST still resume silently.
	s2 := NewState()
	s2.Initialize(protocol.InitializeArguments{})
	s2.SetConnected(true)
	p2 := s2.PlanSetBreakpoints("/b.js", 0, []protocol.SourceBreakpoint{{Line: 1, LogMessage: "hi"}})
	s2.RecordPlaceholderInstalled(p2.InstallPlaceholderPath, "ph-2")
	s2.OnScriptParsed("s2", "/b.js", "/b.js", nil, nil)
	rebind2 := s2.PlanRebindPending()
	_, _ = s2.RecordBreakpointBound(rebind2[0].BPID, "s2", "bp-log", 0, 0)
	if !s2.ShouldResumeAfterPlaceholder("/b.js", "s2", 0) {
		t.Fatal("expected silent resume for logpoint at line 0")
	}
}

func TestSymlinkAliasDedupAndStaleBindRejection(t *testing.T) {
	s := NewState()
	s.Initialize(protocol.InitializeArguments{})
	s.SetConnected(true)

	p1 := s.PlanSetBreakpoints("/link/app.ts", 0, []protocol.SourceBreakpoint{{Line: 2}})
	s.RecordPlaceholderInstalled(p1.InstallPlaceholderPath, "ph-link")

	parsed := s.OnScriptParsed("s1", "/real/app.ts", "/real/app.ts", []string{"/link/app.ts"}, nil)
	if len(parsed.PendingBinds) != 1 {
		t.Fatalf("expected 1 deduplicated bind across alias, got %+v", parsed.PendingBinds)
	}
	if len(parsed.PlaceholdersToRemove) != 1 || parsed.PlaceholdersToRemove[0] != "ph-link" {
		t.Fatalf("expected ph-link removal, got %+v", parsed.PlaceholdersToRemove)
	}
	oldBPID := parsed.PendingBinds[0].BPID

	// Replace breakpoints before the old bind returns.
	p2 := s.PlanSetBreakpoints("/link/app.ts", 0, []protocol.SourceBreakpoint{{Line: 10}})
	if len(p2.Binds) != 1 {
		t.Fatalf("expected immediate rebind on loaded script, got %+v", p2.Binds)
	}
	if _, ok := s.RecordBreakpointBound(oldBPID, "s1", "stale-jsc-id", 1, 0); ok {
		t.Fatal("expected superseded RecordBreakpointBound to return ok=false")
	}
	if _, exists := s.boundBPByJSCID["stale-jsc-id"]; exists {
		t.Fatal("stale JSC ID must not pollute boundBPByJSCID")
	}
}

func TestPauseInspectionVirtualSourceAndEpochInvalidation(t *testing.T) {
	s := NewState()
	s.Initialize(protocol.InitializeArguments{})
	if err := s.BeginLaunch(protocol.LaunchArguments{Program: "/main.ts", StopOnEntry: true}); err != nil {
		t.Fatal(err)
	}
	s.SetConnected(true)

	initialEpoch := s.PauseEpoch()
	stopped := s.ApplyPaused(protocol.JSPausedEvent{
		Reason: "debuggerStatement",
		CallFrames: []protocol.JSCallFrame{
			{
				CallFrameID:  "cf-top",
				FunctionName: "",
				Location:     protocol.JSLocation{ScriptID: "eval-9", LineNumber: 2, ColumnNumber: 4},
				ScopeChain: []protocol.JSScope{
					{Type: "local", Object: protocol.JSRemoteObject{Type: "object", ObjectID: "scope-1"}},
					{Type: "global", Object: protocol.JSRemoteObject{Type: "object", ObjectID: "scope-g"}},
				},
			},
		},
	})
	if stopped.Reason != "entry" {
		t.Fatalf("first stopOnEntry reason = %q, want entry", stopped.Reason)
	}
	if s.PauseEpoch() <= initialEpoch {
		t.Fatal("expected PauseEpoch to advance on ApplyPaused")
	}

	st := s.StackTrace(protocol.StackTraceArguments{ThreadID: MainThreadID})
	if len(st.StackFrames) != 1 || st.StackFrames[0].Name != "(anonymous)" {
		t.Fatalf("unexpected stackTrace: %+v", st)
	}
	ref := st.StackFrames[0].Source.SourceReference
	if ref <= 0 {
		t.Fatalf("expected virtual sourceReference > 0, got %+v", st.StackFrames[0].Source)
	}
	scriptID, err := s.ResolveSourceScriptID(protocol.SourceArguments{SourceReference: ref})
	if err != nil || scriptID != "eval-9" {
		t.Fatalf("ResolveSourceScriptID = (%q, %v), want (eval-9, nil)", scriptID, err)
	}

	scopes, err := s.Scopes(st.StackFrames[0].ID)
	if err != nil || len(scopes.Scopes) != 2 || !scopes.Scopes[1].Expensive {
		t.Fatalf("unexpected scopes: %+v err=%v", scopes, err)
	}
	localRef := scopes.Scopes[0].VariablesReference
	localHandle, ok := s.LookupVar(localRef)
	if !ok || !localHandle.IsScope {
		t.Fatalf("unexpected local handle: %+v ok=%v", localHandle, ok)
	}

	// Build variables with child object ref and pagination.
	vObj := protocol.JSRemoteObject{Type: "object", ObjectID: "obj-1", Description: "Object"}
	vNum := protocol.JSRemoteObject{Type: "number", Value: 99}
	vars := s.BuildVariablesResponse(localHandle, []protocol.JSPropertyDescriptor{
		{Name: "obj", Value: &vObj},
		{Name: "num", Value: &vNum},
	}, 0, 1)
	if len(vars.Variables) != 1 || vars.Variables[0].VariablesReference <= 0 {
		t.Fatalf("unexpected variables response: %+v", vars)
	}
	childRef := vars.Variables[0].VariablesReference

	// PlanSetVariable distinguishes scope vs object handle.
	scopeSet, err := s.PlanSetVariable(protocol.SetVariableArguments{VariablesReference: localRef, Name: "x", Value: "10"})
	if err != nil || !scopeSet.UseCallFrame || !strings.Contains(scopeSet.Expression, "x = (10)") {
		t.Fatalf("unexpected scope set plan: %+v err=%v", scopeSet, err)
	}
	objSet, err := s.PlanSetVariable(protocol.SetVariableArguments{VariablesReference: childRef, Name: "k", Value: "20"})
	if err != nil || objSet.UseCallFrame || !strings.Contains(objSet.FunctionDeclaration, "this[k]") {
		t.Fatalf("unexpected object set plan: %+v err=%v", objSet, err)
	}
	if _, err := s.RecordSetVariableResult(objSet, protocol.JSEvaluateResult{
		WasThrown: true,
		Result:    protocol.JSRemoteObject{Type: "object", Description: "TypeError: read-only"},
	}); err == nil {
		t.Fatal("expected error for thrown setVariable result")
	}

	// PlanEvaluate handles explicit frame, default top frame, and thrown error.
	evalPlan := s.PlanEvaluate(protocol.EvaluateArguments{Expression: "1+1"})
	if evalPlan.CallFrameID != "cf-top" {
		t.Fatalf("expected default top frame cf-top, got %q", evalPlan.CallFrameID)
	}
	if _, err := s.RecordEvaluateResult(evalPlan, protocol.JSEvaluateResult{
		WasThrown: true,
		Result:    protocol.JSRemoteObject{Type: "object", Description: "ReferenceError"},
	}); err == nil {
		t.Fatal("expected error for thrown evaluate")
	}

	// ClearPausedState invalidates frames/vars and advances epoch without rewinding IDs.
	prevEpoch := s.PauseEpoch()
	prevFrameID := st.StackFrames[0].ID
	s.ClearPausedState()
	if s.PauseEpoch() <= prevEpoch {
		t.Fatal("expected PauseEpoch to advance on ClearPausedState")
	}
	if _, err := s.Scopes(prevFrameID); err == nil {
		t.Fatal("expected stale frameId error after ClearPausedState")
	}
	if _, ok := s.LookupVar(localRef); ok {
		t.Fatal("expected stale variablesReference after ClearPausedState")
	}

	// Next pause allocates strictly higher IDs and maps debuggerStatement to "pause".
	stopped2 := s.ApplyPaused(protocol.JSPausedEvent{
		Reason:     "debuggerStatement",
		CallFrames: []protocol.JSCallFrame{{CallFrameID: "cf-2", Location: protocol.JSLocation{ScriptID: "eval-9"}}},
	})
	if stopped2.Reason != "pause" {
		t.Fatalf("second stop reason = %q, want pause", stopped2.Reason)
	}
	st2 := s.StackTrace(protocol.StackTraceArguments{ThreadID: MainThreadID})
	if st2.StackFrames[0].ID <= prevFrameID {
		t.Fatalf("frame ID must be strictly monotonic: got %d <= %d", st2.StackFrames[0].ID, prevFrameID)
	}
}

func TestLifecycleDisconnectExceptionInfoAndLoadedSources(t *testing.T) {
	s := NewState()
	if err := s.BeginLaunch(protocol.LaunchArguments{}); err == nil {
		t.Fatal("expected error when program and runtimeArgs are both empty")
	}
	if err := s.BeginLaunch(protocol.LaunchArguments{Program: "/app.ts"}); err != nil {
		t.Fatal(err)
	}
	if !s.ShouldTerminateOnDisconnect(protocol.DisconnectArguments{}) {
		t.Fatal("launch disconnect should terminate debuggee by default")
	}
	if s.ShouldTerminateOnDisconnect(protocol.DisconnectArguments{TerminateDebuggee: boolPtr(false)}) {
		t.Fatal("explicit TerminateDebuggee=false should be honored")
	}

	wsURL := s.PlanAttach(protocol.AttachArguments{})
	if wsURL != "ws://127.0.0.1:6499/" {
		t.Fatalf("unexpected default attach URL: %q", wsURL)
	}
	if s.ShouldTerminateOnDisconnect(protocol.DisconnectArguments{}) {
		t.Fatal("attach disconnect should not terminate debuggee by default")
	}
	if !s.ShouldTerminateOnDisconnect(protocol.DisconnectArguments{TerminateDebuggee: boolPtr(true)}) {
		t.Fatal("explicit TerminateDebuggee=true should be honored")
	}

	// Exception filters before connect return applyNow=false.
	applyNow, fp := s.SetExceptionBreakpoints([]string{"all", "assert"})
	if applyNow || fp.State != "all" || !fp.Assertions || fp.DebuggerStatements {
		t.Fatalf("unexpected filter result: applyNow=%v plan=%+v", applyNow, fp)
	}
	s.ApplyPaused(protocol.JSPausedEvent{
		Reason:    "exception",
		Exception: &protocol.JSRemoteObject{Type: "object", ClassName: "RangeError", Description: "RangeError: boom"},
	})
	info := s.ExceptionInfo()
	if info.ExceptionID != "RangeError" || info.Description != "RangeError: boom" {
		t.Fatalf("unexpected ExceptionInfo: %+v", info)
	}

	// LoadedSources is deterministically sorted.
	s.OnScriptParsed("b", "/z.ts", "/z.ts", nil, nil)
	s.OnScriptParsed("a", "/a.ts", "/a.ts", nil, nil)
	loaded := s.LoadedSources()
	if len(loaded.Sources) != 2 || loaded.Sources[0].Path != "/a.ts" || loaded.Sources[1].Path != "/z.ts" {
		t.Fatalf("unexpected LoadedSources ordering: %+v", loaded.Sources)
	}
}

func TestDefaultDebuggerFilterAndStopOnEntry(t *testing.T) {
	s := NewState()
	cfg := s.PlanConfigurationDone()
	if !cfg.ApplyExceptionFilters || cfg.ExceptionFilters.State != "none" || !cfg.ExceptionFilters.DebuggerStatements {
		t.Fatalf("expected default debugger filter enabled on fresh state, got %+v", cfg)
	}

	// Even if client explicitly clears exception filters, stopOnEntry must still
	// enable DebuggerStatements during configurationDone so Bun's ?break=1 stops.
	if err := s.BeginLaunch(protocol.LaunchArguments{Program: "/entry.ts", StopOnEntry: true}); err != nil {
		t.Fatal(err)
	}
	s.SetExceptionBreakpoints(nil)
	cfg2 := s.PlanConfigurationDone()
	if !cfg2.ApplyExceptionFilters || cfg2.ExceptionFilters.State != "none" || !cfg2.ExceptionFilters.DebuggerStatements {
		t.Fatalf("expected stopOnEntry to enable DebuggerStatements even with nil filters, got %+v", cfg2)
	}
}
