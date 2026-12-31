// Package adapter implements the Imperative Shell for bun-dap: it owns I/O,
// synchronization, OS path/symlink resolution, DAP wire framing, and JSC RPCs,
// while delegating all state transitions to internal/core.
package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pngdeity/bun-dap/internal/core"
	"github.com/pngdeity/bun-dap/internal/core/sourcemap"
	"github.com/pngdeity/bun-dap/internal/protocol"
	"github.com/pngdeity/bun-dap/internal/shell/dapwire"
	"github.com/pngdeity/bun-dap/internal/shell/jsc"
)

const (
	callTimeout            = 15 * time.Second
	maxQueuedConsoleEvents = 512
)

type jscEvent struct {
	method string
	params json.RawMessage
}

// Session serves one DAP client over a framed stream.
type Session struct {
	conn *dapwire.Conn

	ctx    context.Context
	cancel context.CancelFunc

	evMu         sync.Mutex
	evQueue      []jscEvent
	evConsoleCnt int
	evNotify     chan struct{}
	evDone       chan struct{}

	mu     sync.Mutex
	state  *core.State
	proc   *jsc.Process
	client *jsc.Client

	closeOnce sync.Once
	termOnce  sync.Once
}

// New creates a new DAP adapter session over rwc.
func New(rwc io.ReadWriteCloser) *Session {
	ctx, cancel := context.WithCancel(context.Background())
	return &Session{
		conn:     dapwire.NewConn(rwc),
		ctx:      ctx,
		cancel:   cancel,
		evNotify: make(chan struct{}, 1),
		evDone:   make(chan struct{}),
		state:    core.NewState(),
	}
}

// Serve processes incoming DAP requests until the client disconnects or ctx is cancelled.
func (s *Session) Serve(ctx context.Context) error {
	go s.eventLoop()
	defer func() {
		s.shutdown(true)
		_ = s.conn.Close()
		<-s.evDone
	}()

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = s.conn.Close()
		case <-done:
		}
	}()
	defer close(done)

	for {
		req, err := s.conn.ReadRequest()
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		if s.dispatch(req) {
			return nil
		}
	}
}

func (s *Session) dispatch(req *dapwire.Request) bool {
	var (
		body any
		err  error
		quit bool
	)

	switch req.Command {
	case "initialize":
		body, err = s.handleInitialize(req.Arguments)
		if err == nil {
			_ = s.conn.SendResponse(req, true, "", body)
			_ = s.conn.SendEvent("initialized", nil)
			return false
		}
	case "launch":
		err = s.handleLaunch(req.Arguments)
	case "attach":
		err = s.handleAttach(req.Arguments)
	case "configurationDone":
		err = s.handleConfigurationDone()
	case "disconnect":
		quit = s.handleDisconnect(req.Arguments)
	case "terminate":
		s.shutdown(true)
		s.emitTerminated()
		quit = true
	case "threads":
		s.mu.Lock()
		body = s.state.Threads()
		s.mu.Unlock()
	case "setBreakpoints":
		body, err = s.handleSetBreakpoints(req.Arguments)
	case "setExceptionBreakpoints":
		err = s.handleSetExceptionBreakpoints(req.Arguments)
	case "exceptionInfo":
		s.mu.Lock()
		body = s.state.ExceptionInfo()
		s.mu.Unlock()
	case "stackTrace":
		body = s.handleStackTrace(req.Arguments)
	case "scopes":
		body, err = s.handleScopes(req.Arguments)
	case "variables":
		body, err = s.handleVariables(req.Arguments)
	case "evaluate":
		body, err = s.handleEvaluate(req.Arguments)
	case "setVariable":
		body, err = s.handleSetVariable(req.Arguments)
	case "continue":
		body, err = s.handleContinue()
	case "next":
		err = s.handleStep("Debugger.stepOver")
	case "stepIn":
		err = s.handleStep("Debugger.stepInto")
	case "stepOut":
		err = s.handleStep("Debugger.stepOut")
	case "pause":
		err = s.handlePause()
	case "source":
		body, err = s.handleSource(req.Arguments)
	case "loadedSources":
		s.mu.Lock()
		body = s.state.LoadedSources()
		s.mu.Unlock()
	default:
		err = fmt.Errorf("unsupported command: %s", req.Command)
	}

	if err != nil {
		_ = s.conn.SendResponse(req, false, err.Error(), nil)
		return quit
	}
	_ = s.conn.SendResponse(req, true, "", body)
	return quit
}

func (s *Session) handleInitialize(raw json.RawMessage) (protocol.Capabilities, error) {
	var args protocol.InitializeArguments
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return protocol.Capabilities{}, fmt.Errorf("initialize: %w", err)
		}
	}
	s.mu.Lock()
	caps := s.state.Initialize(args)
	s.mu.Unlock()
	return caps, nil
}

func (s *Session) handleLaunch(raw json.RawMessage) error {
	var args protocol.LaunchArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return fmt.Errorf("launch: %w", err)
	}
	s.mu.Lock()
	err := s.state.BeginLaunch(args)
	name := s.state.LaunchProcessName(args)
	s.mu.Unlock()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	proc, err := jsc.Launch(ctx, jsc.LaunchConfig{
		Runtime:     args.Runtime,
		RuntimeArgs: args.RuntimeArgs,
		Program:     args.Program,
		Args:        args.Args,
		Cwd:         args.Cwd,
		Env:         args.Env,
		StrictEnv:   args.StrictEnv,
		Mode:        args.Mode,
		StopOnEntry: args.StopOnEntry,
	}, func(category, text string) {
		_ = s.conn.SendEvent("output", protocol.OutputEventBody{Category: category, Output: text})
	}, func(code int) {
		_ = s.conn.SendEvent("exited", protocol.ExitedEventBody{ExitCode: code})
		s.emitTerminated()
	})
	if err != nil {
		return err
	}

	client, err := s.dialInspectorWithRetry(ctx, proc.InspectURL)
	if err != nil {
		_ = proc.Close()
		return err
	}

	s.mu.Lock()
	s.proc = proc
	s.client = client
	s.state.SetConnected(true)
	s.mu.Unlock()

	if err := s.enableDomains(ctx); err != nil {
		s.shutdown(true)
		return err
	}

	_ = s.conn.SendEvent("process", protocol.ProcessEventBody{
		Name:            name,
		SystemProcessID: proc.PID,
		IsLocalProcess:  true,
		StartMethod:     "launch",
	})
	return nil
}

func (s *Session) handleAttach(raw json.RawMessage) error {
	var args protocol.AttachArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return fmt.Errorf("attach: %w", err)
	}
	s.mu.Lock()
	wsURL := s.state.PlanAttach(args)
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	client, err := s.dialInspectorWithRetry(ctx, wsURL)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.client = client
	s.state.SetConnected(true)
	s.mu.Unlock()

	if err := s.enableDomains(ctx); err != nil {
		s.shutdown(false)
		return err
	}

	_ = s.conn.SendEvent("process", protocol.ProcessEventBody{
		Name:           wsURL,
		IsLocalProcess: true,
		StartMethod:    "attach",
	})
	return nil
}

func (s *Session) dialInspectorWithRetry(ctx context.Context, wsURL string) (*jsc.Client, error) {
	var lastErr error
	for i := 0; i < 10; i++ {
		c, err := jsc.Dial(ctx, wsURL, s.enqueueEvent, func(_ error) {
			s.mu.Lock()
			isLaunch := s.state.IsLaunch()
			s.mu.Unlock()
			if !isLaunch {
				s.emitTerminated()
			}
		})
		if err == nil {
			return c, nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, lastErr
		case <-time.After(time.Duration(25*(i+1)) * time.Millisecond):
		}
	}
	return nil, lastErr
}

func (s *Session) enableDomains(ctx context.Context) error {
	c := s.getClient()
	if c == nil {
		return errors.New("inspector not connected")
	}
	for _, method := range []string{"Inspector.enable", "Runtime.enable", "Console.enable", "Debugger.enable"} {
		if err := c.Call(ctx, method, nil, nil); err != nil {
			if method == "Debugger.enable" && strings.Contains(err.Error(), "already enabled") {
				continue
			}
			return fmt.Errorf("%s: %w", method, err)
		}
	}
	_ = c.Call(ctx, "Debugger.setAsyncStackTraceDepth", map[string]any{"depth": 200}, nil)
	return nil
}

func (s *Session) handleConfigurationDone() error {
	c := s.getClient()
	if c == nil {
		return errors.New("configurationDone: inspector not connected")
	}
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	s.mu.Lock()
	plan := s.state.PlanConfigurationDone()
	s.mu.Unlock()

	if err := c.Call(ctx, "Debugger.setBreakpointsActive", map[string]any{"active": plan.BreakpointsActive}, nil); err != nil {
		return err
	}
	if plan.ApplyExceptionFilters {
		_ = s.applyExceptionFilterPlan(ctx, plan.ExceptionFilters)
	}
	for _, p := range plan.PlaceholdersToInstall {
		s.installPlaceholder(ctx, c, p)
	}
	s.rebindAllPendingBreakpoints(ctx)
	return c.Call(ctx, "Inspector.initialized", nil, nil)
}

func (s *Session) handleDisconnect(raw json.RawMessage) bool {
	var args protocol.DisconnectArguments
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &args)
	}
	s.mu.Lock()
	terminate := s.state.ShouldTerminateOnDisconnect(args)
	s.mu.Unlock()
	s.shutdown(terminate)
	return true
}

func (s *Session) handleSetBreakpoints(raw json.RawMessage) (protocol.SetBreakpointsResponseBody, error) {
	var args protocol.SetBreakpointsArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return protocol.SetBreakpointsResponseBody{}, fmt.Errorf("setBreakpoints: %w", err)
	}
	key := s.normalizePath(args.Source.Path)
	if key == "" && args.Source.SourceReference > 0 {
		key = fmt.Sprintf("ref:%d", args.Source.SourceReference)
	}

	s.mu.Lock()
	plan := s.state.PlanSetBreakpoints(key, args.Source.SourceReference, args.Breakpoints)
	s.mu.Unlock()

	c := s.getClient()
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	if c != nil {
		for _, id := range plan.RemoveJSCIDs {
			_ = c.Call(ctx, "Debugger.removeBreakpoint", map[string]any{"breakpointId": id}, nil)
		}
		if plan.InstallPlaceholderPath != "" {
			s.installPlaceholder(ctx, c, plan.InstallPlaceholderPath)
		}
		if plan.RemovePlaceholderJSCID != "" {
			_ = c.Call(ctx, "Debugger.removeBreakpoint", map[string]any{"breakpointId": plan.RemovePlaceholderJSCID}, nil)
		}
		for _, bpPlan := range plan.Binds {
			s.executeBindPlan(ctx, c, bpPlan)
		}
	}

	s.mu.Lock()
	resp := s.state.BuildSetBreakpointsResponse(key, args.Source)
	s.mu.Unlock()
	return resp, nil
}

func (s *Session) installPlaceholder(ctx context.Context, c *jsc.Client, normPath string) {
	s.mu.Lock()
	exists := s.state.HasPlaceholder(normPath)
	s.mu.Unlock()
	if exists {
		return
	}
	var res struct {
		BreakpointID string `json:"breakpointId"`
	}
	if err := c.Call(ctx, "Debugger.setBreakpointByUrl", map[string]any{
		"url":        normPath,
		"lineNumber": 0,
	}, &res); err != nil || res.BreakpointID == "" {
		return
	}
	s.mu.Lock()
	s.state.RecordPlaceholderInstalled(normPath, res.BreakpointID)
	s.mu.Unlock()
}

func (s *Session) executeBindPlan(ctx context.Context, c *jsc.Client, plan core.BindPlan) {
	params := map[string]any{
		"location": map[string]any{
			"scriptId":     plan.ScriptID,
			"lineNumber":   plan.GenLine0,
			"columnNumber": plan.GenCol0,
		},
	}
	if len(plan.Options) > 0 {
		params["options"] = plan.Options
	}

	var result struct {
		BreakpointID   string              `json:"breakpointId"`
		ActualLocation protocol.JSLocation `json:"actualLocation"`
	}
	if err := c.Call(ctx, "Debugger.setBreakpoint", params, &result); err != nil {
		return
	}

	s.mu.Lock()
	ev, ok := s.state.RecordBreakpointBound(
		plan.BPID,
		plan.ScriptID,
		result.BreakpointID,
		result.ActualLocation.LineNumber,
		result.ActualLocation.ColumnNumber,
	)
	s.mu.Unlock()

	if !ok {
		if result.BreakpointID != "" {
			_ = c.Call(ctx, "Debugger.removeBreakpoint", map[string]any{"breakpointId": result.BreakpointID}, nil)
		}
		return
	}
	if plan.Notify {
		_ = s.conn.SendEvent("breakpoint", ev)
	}
}

func (s *Session) rebindAllPendingBreakpoints(ctx context.Context) {
	c := s.getClient()
	if c == nil {
		return
	}
	s.mu.Lock()
	plans := s.state.PlanRebindPending()
	s.mu.Unlock()
	for _, p := range plans {
		s.executeBindPlan(ctx, c, p)
	}
}

func (s *Session) handleSetExceptionBreakpoints(raw json.RawMessage) error {
	var args protocol.SetExceptionBreakpointsArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return fmt.Errorf("setExceptionBreakpoints: %w", err)
	}
	s.mu.Lock()
	applyNow, plan := s.state.SetExceptionBreakpoints(args.Filters)
	s.mu.Unlock()
	if !applyNow {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()
	return s.applyExceptionFilterPlan(ctx, plan)
}

func (s *Session) applyExceptionFilterPlan(ctx context.Context, plan core.ExceptionFilterPlan) error {
	c := s.getClient()
	if c == nil {
		return nil
	}
	if err := c.Call(ctx, "Debugger.setPauseOnExceptions", map[string]any{"state": plan.State}, nil); err != nil {
		return err
	}
	_ = c.Call(ctx, "Debugger.setPauseOnDebuggerStatements", map[string]any{"enabled": plan.DebuggerStatements}, nil)
	_ = c.Call(ctx, "Debugger.setPauseOnAssertions", map[string]any{"enabled": plan.Assertions}, nil)
	return nil
}

func (s *Session) handleStackTrace(raw json.RawMessage) protocol.StackTraceResponseBody {
	var args protocol.StackTraceArguments
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &args)
	}
	s.mu.Lock()
	body := s.state.StackTrace(args)
	s.mu.Unlock()
	return body
}

func (s *Session) handleScopes(raw json.RawMessage) (protocol.ScopesResponseBody, error) {
	var args protocol.ScopesArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return protocol.ScopesResponseBody{}, fmt.Errorf("scopes: %w", err)
	}
	s.mu.Lock()
	body, err := s.state.Scopes(args.FrameID)
	s.mu.Unlock()
	return body, err
}

func (s *Session) handleVariables(raw json.RawMessage) (protocol.VariablesResponseBody, error) {
	var args protocol.VariablesArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return protocol.VariablesResponseBody{}, fmt.Errorf("variables: %w", err)
	}
	s.mu.Lock()
	h, ok := s.state.LookupVar(args.VariablesReference)
	s.mu.Unlock()
	if !ok {
		return protocol.VariablesResponseBody{}, fmt.Errorf("variables: unknown variablesReference %d", args.VariablesReference)
	}
	c := s.getClient()
	if c == nil {
		return protocol.VariablesResponseBody{}, errors.New("variables: inspector not connected")
	}

	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	var result struct {
		Properties []protocol.JSPropertyDescriptor `json:"properties"`
	}
	if err := c.Call(ctx, "Runtime.getProperties", map[string]any{
		"objectId":        h.ObjectID,
		"ownProperties":   true,
		"generatePreview": true,
	}, &result); err != nil {
		return protocol.VariablesResponseBody{}, err
	}

	s.mu.Lock()
	body := s.state.BuildVariablesResponse(h, result.Properties, args.Start, args.Count)
	s.mu.Unlock()
	return body, nil
}

func (s *Session) handleEvaluate(raw json.RawMessage) (protocol.EvaluateResponseBody, error) {
	var args protocol.EvaluateArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return protocol.EvaluateResponseBody{}, fmt.Errorf("evaluate: %w", err)
	}
	c := s.getClient()
	if c == nil {
		return protocol.EvaluateResponseBody{}, errors.New("evaluate: inspector not connected")
	}

	s.mu.Lock()
	plan := s.state.PlanEvaluate(args)
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	var resp protocol.JSEvaluateResult
	if plan.CallFrameID != "" {
		if err := c.Call(ctx, "Debugger.evaluateOnCallFrame", map[string]any{
			"callFrameId":           plan.CallFrameID,
			"expression":            plan.Expression,
			"objectGroup":           "dap-eval",
			"includeCommandLineAPI": true,
			"returnByValue":         false,
			"generatePreview":       true,
		}, &resp); err != nil {
			return protocol.EvaluateResponseBody{}, err
		}
	} else {
		if err := c.Call(ctx, "Runtime.evaluate", map[string]any{
			"expression":            plan.Expression,
			"objectGroup":           "dap-eval",
			"includeCommandLineAPI": true,
			"returnByValue":         false,
			"generatePreview":       true,
		}, &resp); err != nil {
			return protocol.EvaluateResponseBody{}, err
		}
	}

	s.mu.Lock()
	body, err := s.state.RecordEvaluateResult(plan, resp)
	s.mu.Unlock()
	return body, err
}

func (s *Session) handleSetVariable(raw json.RawMessage) (protocol.SetVariableResponseBody, error) {
	var args protocol.SetVariableArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return protocol.SetVariableResponseBody{}, fmt.Errorf("setVariable: %w", err)
	}
	s.mu.Lock()
	plan, err := s.state.PlanSetVariable(args)
	s.mu.Unlock()
	if err != nil {
		return protocol.SetVariableResponseBody{}, err
	}
	c := s.getClient()
	if c == nil {
		return protocol.SetVariableResponseBody{}, errors.New("setVariable: inspector not connected")
	}

	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	var resp protocol.JSEvaluateResult
	if plan.UseCallFrame {
		if err := c.Call(ctx, "Debugger.evaluateOnCallFrame", map[string]any{
			"callFrameId":     plan.Handle.CallFrameID,
			"expression":      plan.Expression,
			"returnByValue":   false,
			"generatePreview": true,
		}, &resp); err != nil {
			return protocol.SetVariableResponseBody{}, err
		}
	} else {
		if err := c.Call(ctx, "Runtime.callFunctionOn", map[string]any{
			"objectId":            plan.Handle.ObjectID,
			"functionDeclaration": plan.FunctionDeclaration,
			"arguments":           []map[string]any{{"value": plan.PropertyName}},
			"returnByValue":       false,
			"generatePreview":     true,
		}, &resp); err != nil {
			return protocol.SetVariableResponseBody{}, err
		}
	}

	s.mu.Lock()
	body, err := s.state.RecordSetVariableResult(plan, resp)
	s.mu.Unlock()
	return body, err
}

func (s *Session) handleContinue() (protocol.ContinueResponseBody, error) {
	if err := s.handleStep("Debugger.resume"); err != nil {
		return protocol.ContinueResponseBody{}, err
	}
	return protocol.ContinueResponseBody{AllThreadsContinued: true}, nil
}

func (s *Session) handleStep(method string) error {
	c := s.getClient()
	if c == nil || c.IsClosed() {
		return errors.New("inspector not connected")
	}
	s.clearPausedState()
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()
	if err := c.Call(ctx, method, nil, nil); err != nil && !errors.Is(err, jsc.ErrClosed) {
		return err
	}
	_ = s.conn.SendEvent("continued", protocol.ContinuedEventBody{
		ThreadID:            core.MainThreadID,
		AllThreadsContinued: true,
	})
	return nil
}

func (s *Session) handlePause() error {
	c := s.getClient()
	if c == nil {
		return errors.New("inspector not connected")
	}
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()
	return c.Call(ctx, "Debugger.pause", nil, nil)
}

func (s *Session) handleSource(raw json.RawMessage) (protocol.SourceResponseBody, error) {
	var args protocol.SourceArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return protocol.SourceResponseBody{}, fmt.Errorf("source: %w", err)
	}
	s.mu.Lock()
	scriptID, err := s.state.ResolveSourceScriptID(args)
	s.mu.Unlock()
	if err != nil {
		return protocol.SourceResponseBody{}, err
	}
	c := s.getClient()
	if c == nil {
		return protocol.SourceResponseBody{}, errors.New("source: inspector not connected")
	}
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()
	var resp struct {
		ScriptSource string `json:"scriptSource"`
	}
	if err := c.Call(ctx, "Debugger.getScriptSource", map[string]any{"scriptId": scriptID}, &resp); err != nil {
		return protocol.SourceResponseBody{}, err
	}
	return protocol.SourceResponseBody{
		Content:  resp.ScriptSource,
		MimeType: "application/javascript",
	}, nil
}

func (s *Session) enqueueEvent(method string, params json.RawMessage) {
	if s.ctx.Err() != nil {
		return
	}
	s.evMu.Lock()
	if method == "Console.messageAdded" {
		if s.evConsoleCnt >= maxQueuedConsoleEvents {
			s.evMu.Unlock()
			return
		}
		s.evConsoleCnt++
	}
	s.evQueue = append(s.evQueue, jscEvent{method: method, params: params})
	s.evMu.Unlock()

	select {
	case s.evNotify <- struct{}{}:
	default:
	}
}

func (s *Session) dequeueEvent() (jscEvent, bool) {
	s.evMu.Lock()
	defer s.evMu.Unlock()
	if len(s.evQueue) == 0 {
		return jscEvent{}, false
	}
	ev := s.evQueue[0]
	s.evQueue[0] = jscEvent{}
	s.evQueue = s.evQueue[1:]
	if len(s.evQueue) == 0 {
		s.evQueue = nil
	}
	if ev.method == "Console.messageAdded" && s.evConsoleCnt > 0 {
		s.evConsoleCnt--
	}
	return ev, true
}

func (s *Session) eventLoop() {
	defer close(s.evDone)
	for {
		if s.ctx.Err() != nil {
			return
		}
		for {
			if s.ctx.Err() != nil {
				return
			}
			ev, ok := s.dequeueEvent()
			if !ok {
				break
			}
			s.handleJSCEvent(ev.method, ev.params)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.evNotify:
		}
	}
}

func (s *Session) handleJSCEvent(method string, params json.RawMessage) {
	switch method {
	case "Debugger.scriptParsed":
		s.onScriptParsed(params)
	case "Debugger.paused":
		s.onPaused(params)
	case "Debugger.resumed":
		s.clearPausedState()
	case "Console.messageAdded":
		s.onConsoleMessage(params)
	}
}

func (s *Session) onScriptParsed(params json.RawMessage) {
	var ev struct {
		ScriptID     string `json:"scriptId"`
		URL          string `json:"url"`
		SourceMapURL string `json:"sourceMapURL"`
	}
	if err := json.Unmarshal(params, &ev); err != nil || ev.ScriptID == "" {
		return
	}

	var sm *sourcemap.Map
	if ev.SourceMapURL != "" {
		if parsed, err := jsc.ParseSourceMapURL(ev.SourceMapURL); err == nil {
			sm = parsed
		}
	}
	primaryPath, aliasPaths := s.resolveScriptPaths(ev.URL)

	s.mu.Lock()
	plan := s.state.OnScriptParsed(ev.ScriptID, ev.URL, primaryPath, aliasPaths, sm)
	s.mu.Unlock()

	if len(plan.PendingBinds) == 0 && len(plan.PlaceholdersToRemove) == 0 {
		return
	}
	c := s.getClient()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()
	for _, bpPlan := range plan.PendingBinds {
		s.executeBindPlan(ctx, c, bpPlan)
	}
	for _, phID := range plan.PlaceholdersToRemove {
		_ = c.Call(ctx, "Debugger.removeBreakpoint", map[string]any{"breakpointId": phID}, nil)
	}
}

func (s *Session) onPaused(params json.RawMessage) {
	var raw struct {
		CallFrames []protocol.JSCallFrame `json:"callFrames"`
		Reason     string                 `json:"reason"`
		Data       json.RawMessage        `json:"data,omitempty"`
	}
	if err := json.Unmarshal(params, &raw); err != nil {
		return
	}
	ev := protocol.JSPausedEvent{
		CallFrames: raw.CallFrames,
		Reason:     raw.Reason,
	}
	if len(raw.Data) > 0 {
		switch strings.ToLower(raw.Reason) {
		case "breakpoint":
			var data struct {
				BreakpointID string `json:"breakpointId"`
			}
			if json.Unmarshal(raw.Data, &data) == nil {
				ev.BreakpointID = data.BreakpointID
			}
		case "exception", "assert":
			var exc protocol.JSRemoteObject
			if json.Unmarshal(raw.Data, &exc) == nil {
				ev.Exception = &exc
			}
		}
	}

	if s.handlePlaceholderPause(ev) {
		return
	}

	s.mu.Lock()
	stopped := s.state.ApplyPaused(ev)
	s.mu.Unlock()
	_ = s.conn.SendEvent("stopped", stopped)
}

func (s *Session) handlePlaceholderPause(ev protocol.JSPausedEvent) bool {
	s.mu.Lock()
	plan := s.state.BeginPlaceholderPause(ev)
	s.mu.Unlock()
	if !plan.IsPlaceholder {
		return false
	}

	c := s.getClient()
	if c == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	for _, bpPlan := range plan.PendingBinds {
		s.executeBindPlan(ctx, c, bpPlan)
	}
	s.mu.Lock()
	resume := s.state.ShouldResumeAfterPlaceholder(plan.PlaceholderPath, plan.ScriptID, plan.TopLine0)
	s.mu.Unlock()
	if !resume {
		return false
	}
	_ = c.Call(ctx, "Debugger.resume", nil, nil)
	return true
}

func (s *Session) onConsoleMessage(params json.RawMessage) {
	var ev struct {
		Message protocol.JSConsoleMessage `json:"message"`
	}
	if err := json.Unmarshal(params, &ev); err != nil {
		return
	}
	body, ok := core.FormatConsoleMessage(ev.Message)
	if !ok {
		return
	}
	_ = s.conn.SendEvent("output", body)
}

func (s *Session) clearPausedState() {
	s.mu.Lock()
	s.state.ClearPausedState()
	s.mu.Unlock()
}

func (s *Session) resolveScriptPaths(rawURL string) (string, []string) {
	if rawURL == "" || !filepath.IsAbs(rawURL) {
		return "", nil
	}
	clean := filepath.Clean(rawURL)
	norm := s.normalizePath(rawURL)
	if clean != norm {
		return norm, []string{clean}
	}
	return norm, nil
}

func (s *Session) normalizePath(p string) string {
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		s.mu.Lock()
		cwd := s.state.Cwd()
		s.mu.Unlock()
		if cwd != "" {
			p = filepath.Join(cwd, p)
		} else if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
	}
	p = filepath.Clean(p)
	if realPath, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(realPath)
	}
	return p
}

func (s *Session) getClient() *jsc.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

func (s *Session) emitTerminated() {
	s.termOnce.Do(func() {
		_ = s.conn.SendEvent("terminated", nil)
	})
}

func (s *Session) shutdown(terminateProc bool) {
	s.closeOnce.Do(func() {
		s.cancel()
		s.mu.Lock()
		c := s.client
		p := s.proc
		s.client = nil
		s.proc = nil
		s.state.SetConnected(false)
		s.mu.Unlock()
		if c != nil {
			_ = c.Close()
		}
		if p != nil && terminateProc {
			_ = p.Close()
		}
	})
}
