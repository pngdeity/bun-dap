// Package adapter implements a standalone Debug Adapter Protocol (DAP) server
// backed by Bun's JavaScriptCore (WebKit) Inspector Protocol.
package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pngdeity/bun-dap/internal/dap"
	"github.com/pngdeity/bun-dap/internal/jsc"
	"github.com/pngdeity/bun-dap/internal/sourcemap"
)

const (
	mainThreadID = 1
	callTimeout  = 15 * time.Second
)

type jscEvent struct {
	method string
	params json.RawMessage
}

type scriptInfo struct {
	id        string
	url       string
	path      string // normalized absolute path if file-backed
	sourceRef int
	sm        *sourcemap.Map
}

type desiredBP struct {
	id         int
	req        dap.SourceBreakpoint
	jscID      string
	verified   bool
	boundLine0 int
	boundCol0  int
}

type frameInfo struct {
	id          int
	callFrameID string
	name        string
	scriptID    string
	line0       int
	col0        int
	scopeChain  []jscScope
}

type varHandle struct {
	frameID     int
	callFrameID string
	objectID    string
	isScope     bool
}

type jscLocation struct {
	ScriptID     string `json:"scriptId"`
	LineNumber   int    `json:"lineNumber"`
	ColumnNumber int    `json:"columnNumber"`
}

type jscScope struct {
	Type   string          `json:"type"`
	Name   string          `json:"name,omitempty"`
	Object jscRemoteObject `json:"object"`
}

type jscCallFrame struct {
	CallFrameID  string      `json:"callFrameId"`
	FunctionName string      `json:"functionName"`
	Location     jscLocation `json:"location"`
	ScopeChain   []jscScope  `json:"scopeChain"`
}

type jscRemoteObject struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype,omitempty"`
	ClassName   string `json:"className,omitempty"`
	Value       any    `json:"value,omitempty"`
	Description string `json:"description,omitempty"`
	ObjectID    string `json:"objectId,omitempty"`
}

type jscPropertyDescriptor struct {
	Name  string           `json:"name"`
	Value *jscRemoteObject `json:"value,omitempty"`
	Get   *jscRemoteObject `json:"get,omitempty"`
}

// Session serves one DAP client over a framed stream.
type Session struct {
	conn *dap.Conn

	ctx    context.Context
	cancel context.CancelFunc

	evCh   chan jscEvent
	evDone chan struct{}

	mu              sync.Mutex
	lineOffset      int
	colOffset       int
	clientConnected bool
	configDone      bool
	isLaunch        bool
	stopOnEntry     bool
	stoppedOnce     bool
	noDebug         bool
	cwd             string
	excFilters      []string

	proc   *jsc.Process
	client *jsc.Client

	nextBPID      int
	nextSourceRef int
	nextFrameID   int
	nextVarRef    int

	scriptsByID        map[string]*scriptInfo
	scriptsByPath      map[string]*scriptInfo
	scriptsByRef       map[int]*scriptInfo
	desiredBPs         map[string][]*desiredBP
	boundBPByJSCID     map[string]*desiredBP
	placeholderByPath  map[string]string
	placeholderByJSCID map[string]string

	frames        []frameInfo
	frameByID     map[int]frameInfo
	varByRef      map[int]varHandle
	lastException *jscRemoteObject

	closeOnce sync.Once
	termOnce  sync.Once
}

// New creates a new DAP adapter session over rwc.
func New(rwc io.ReadWriteCloser) *Session {
	ctx, cancel := context.WithCancel(context.Background())
	return &Session{
		conn:               dap.NewConn(rwc),
		ctx:                ctx,
		cancel:             cancel,
		evCh:               make(chan jscEvent, 256),
		evDone:             make(chan struct{}),
		lineOffset:         1,
		colOffset:          1,
		scriptsByID:        make(map[string]*scriptInfo),
		scriptsByPath:      make(map[string]*scriptInfo),
		scriptsByRef:       make(map[int]*scriptInfo),
		desiredBPs:         make(map[string][]*desiredBP),
		boundBPByJSCID:     make(map[string]*desiredBP),
		placeholderByPath:  make(map[string]string),
		placeholderByJSCID: make(map[string]string),
		frameByID:          make(map[int]frameInfo),
		varByRef:           make(map[int]varHandle),
	}
}

// Serve processes incoming DAP requests until the client disconnects or ctx is cancelled.
func (s *Session) Serve(ctx context.Context) error {
	go s.eventLoop()
	defer func() {
		s.shutdown(true)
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
		quit := s.dispatch(req)
		if quit {
			return nil
		}
	}
}

func (s *Session) dispatch(req *dap.Request) bool {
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
		body = dap.ThreadsResponseBody{
			Threads: []dap.Thread{{ID: mainThreadID, Name: "main"}},
		}
	case "setBreakpoints":
		body, err = s.handleSetBreakpoints(req.Arguments)
	case "setExceptionBreakpoints":
		err = s.handleSetExceptionBreakpoints(req.Arguments)
	case "exceptionInfo":
		body = s.handleExceptionInfo()
	case "stackTrace":
		body, err = s.handleStackTrace(req.Arguments)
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
		body = s.handleLoadedSources()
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

func (s *Session) handleInitialize(raw json.RawMessage) (dap.Capabilities, error) {
	var args dap.InitializeArguments
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return dap.Capabilities{}, fmt.Errorf("initialize: %w", err)
		}
	}
	s.mu.Lock()
	if args.LinesStartAt1 != nil && !*args.LinesStartAt1 {
		s.lineOffset = 0
	} else {
		s.lineOffset = 1
	}
	if args.ColumnsStartAt1 != nil && !*args.ColumnsStartAt1 {
		s.colOffset = 0
	} else {
		s.colOffset = 1
	}
	s.mu.Unlock()

	return dap.Capabilities{
		SupportsConfigurationDoneRequest:  true,
		SupportsConditionalBreakpoints:    true,
		SupportsHitConditionalBreakpoints: true,
		SupportsEvaluateForHovers:         true,
		SupportsSetVariable:               true,
		SupportsExceptionInfoRequest:      true,
		SupportsTerminateRequest:          true,
		SupportTerminateDebuggee:          true,
		SupportsLoadedSourcesRequest:      true,
		SupportsLogPoints:                 true,
		ExceptionBreakpointFilters: []dap.ExceptionBreakpointsFilter{
			{Filter: "all", Label: "All Exceptions", Description: "Break on all thrown errors, even if caught."},
			{Filter: "uncaught", Label: "Uncaught Exceptions", Description: "Break only on uncaught exceptions and rejections."},
			{Filter: "debugger", Label: "Debugger Statements", Default: true, Description: "Break on `debugger` statements."},
			{Filter: "assert", Label: "Assertion Failures", Description: "Break on failed assertions."},
		},
	}, nil
}

func (s *Session) handleLaunch(raw json.RawMessage) error {
	var args dap.LaunchArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return fmt.Errorf("launch: %w", err)
	}
	if args.Program == "" && len(args.RuntimeArgs) == 0 {
		return errors.New("launch: program or runtimeArgs is required")
	}

	s.mu.Lock()
	s.isLaunch = true
	s.stopOnEntry = args.StopOnEntry
	s.noDebug = args.NoDebug
	s.cwd = args.Cwd
	s.mu.Unlock()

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
		_ = s.conn.SendEvent("output", dap.OutputEventBody{Category: category, Output: text})
	}, func(code int) {
		_ = s.conn.SendEvent("exited", dap.ExitedEventBody{ExitCode: code})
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
	s.clientConnected = true
	s.mu.Unlock()

	if err := s.enableDomains(ctx); err != nil {
		s.shutdown(true)
		return err
	}

	name := args.Program
	if name == "" {
		name = strings.Join(args.RuntimeArgs, " ")
	}
	_ = s.conn.SendEvent("process", dap.ProcessEventBody{
		Name:            name,
		SystemProcessID: proc.PID,
		IsLocalProcess:  true,
		StartMethod:     "launch",
	})
	return nil
}

func (s *Session) handleAttach(raw json.RawMessage) error {
	var args dap.AttachArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return fmt.Errorf("attach: %w", err)
	}
	wsURL := strings.TrimSpace(args.URL)
	if wsURL == "" {
		host := args.Host
		if host == "" {
			host = "127.0.0.1"
		}
		port := args.Port
		if port == 0 {
			port = 6499
		}
		wsURL = fmt.Sprintf("ws://%s:%d/", host, port)
	}

	s.mu.Lock()
	s.isLaunch = false
	s.stopOnEntry = args.StopOnEntry
	s.noDebug = args.NoDebug
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	client, err := s.dialInspectorWithRetry(ctx, wsURL)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.client = client
	s.clientConnected = true
	s.mu.Unlock()

	if err := s.enableDomains(ctx); err != nil {
		s.shutdown(false)
		return err
	}

	_ = s.conn.SendEvent("process", dap.ProcessEventBody{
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
			isLaunch := s.isLaunch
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

	var placeholders []string
	s.mu.Lock()
	s.configDone = true
	noDebug := s.noDebug
	filters := append([]string(nil), s.excFilters...)
	for path, list := range s.desiredBPs {
		if len(list) == 0 || strings.HasPrefix(path, "ref:") {
			continue
		}
		if _, loaded := s.scriptsByPath[path]; !loaded {
			if _, hasPH := s.placeholderByPath[path]; !hasPH {
				placeholders = append(placeholders, path)
			}
		}
	}
	s.mu.Unlock()

	if err := c.Call(ctx, "Debugger.setBreakpointsActive", map[string]any{"active": !noDebug}, nil); err != nil {
		return err
	}
	if len(filters) > 0 {
		_ = s.applyExceptionFilters(ctx, filters)
	}
	for _, p := range placeholders {
		s.installPlaceholder(ctx, c, p)
	}
	s.rebindAllPendingBreakpoints(ctx)
	return c.Call(ctx, "Inspector.initialized", nil, nil)
}

func (s *Session) handleDisconnect(raw json.RawMessage) bool {
	var args dap.DisconnectArguments
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &args)
	}
	s.mu.Lock()
	terminate := s.isLaunch
	if args.TerminateDebuggee != nil {
		terminate = *args.TerminateDebuggee
	}
	s.mu.Unlock()
	s.shutdown(terminate)
	return true
}

func (s *Session) handleSetBreakpoints(raw json.RawMessage) (dap.SetBreakpointsResponseBody, error) {
	var args dap.SetBreakpointsArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return dap.SetBreakpointsResponseBody{}, fmt.Errorf("setBreakpoints: %w", err)
	}
	key := s.normalizePath(args.Source.Path)
	if key == "" && args.Source.SourceReference > 0 {
		key = fmt.Sprintf("ref:%d", args.Source.SourceReference)
	}

	// Remove any previously installed breakpoints for this source.
	s.mu.Lock()
	old := s.desiredBPs[key]
	var removeIDs []string
	for _, bp := range old {
		if bp.jscID != "" {
			removeIDs = append(removeIDs, bp.jscID)
			delete(s.boundBPByJSCID, bp.jscID)
		}
	}
	newBPs := make([]*desiredBP, 0, len(args.Breakpoints))
	for _, req := range args.Breakpoints {
		s.nextBPID++
		newBPs = append(newBPs, &desiredBP{
			id:  s.nextBPID,
			req: req,
		})
	}
	s.desiredBPs[key] = newBPs
	script := s.lookupScriptLocked(key, args.Source.SourceReference)
	lineOff, colOff := s.lineOffset, s.colOffset
	s.mu.Unlock()

	c := s.getClient()
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()
	if c != nil {
		for _, id := range removeIDs {
			_ = c.Call(ctx, "Debugger.removeBreakpoint", map[string]any{"breakpointId": id}, nil)
		}
	}

	if c != nil && script == nil && key != "" && !strings.HasPrefix(key, "ref:") {
		if len(newBPs) > 0 {
			s.installPlaceholder(ctx, c, key)
		} else {
			s.removePlaceholder(ctx, c, key)
		}
	}

	out := make([]dap.Breakpoint, 0, len(newBPs))
	for _, bp := range newBPs {
		if c != nil && script != nil {
			s.bindBreakpoint(ctx, c, script, bp, false)
		}
		res := dap.Breakpoint{
			ID:       bp.id,
			Verified: bp.verified,
			Line:     bp.req.Line,
			Column:   bp.req.Column,
		}
		if bp.verified {
			res.Line = bp.boundLine0 + lineOff
			res.Column = bp.boundCol0 + colOff
			if args.Source.Path != "" || args.Source.SourceReference > 0 {
				src := args.Source
				res.Source = &src
			}
		} else {
			res.Message = "Pending script load"
		}
		out = append(out, res)
	}
	return dap.SetBreakpointsResponseBody{Breakpoints: out}, nil
}

func (s *Session) installPlaceholder(ctx context.Context, c *jsc.Client, normPath string) {
	s.mu.Lock()
	_, exists := s.placeholderByPath[normPath]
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
	s.placeholderByPath[normPath] = res.BreakpointID
	s.placeholderByJSCID[res.BreakpointID] = normPath
	s.mu.Unlock()
}

func (s *Session) removePlaceholder(ctx context.Context, c *jsc.Client, normPath string) {
	s.mu.Lock()
	id, ok := s.placeholderByPath[normPath]
	if ok {
		delete(s.placeholderByPath, normPath)
	}
	s.mu.Unlock()
	if ok && c != nil {
		_ = c.Call(ctx, "Debugger.removeBreakpoint", map[string]any{"breakpointId": id}, nil)
	}
}

func (s *Session) lookupScriptLocked(normPath string, sourceRef int) *scriptInfo {
	if sourceRef > 0 {
		if sc, ok := s.scriptsByRef[sourceRef]; ok {
			return sc
		}
	}
	if sc, ok := s.scriptsByPath[normPath]; ok {
		return sc
	}
	return nil
}

func (s *Session) bindBreakpoint(ctx context.Context, c *jsc.Client, sc *scriptInfo, bp *desiredBP, notify bool) {
	s.mu.Lock()
	lineOff, colOff := s.lineOffset, s.colOffset
	s.mu.Unlock()

	origLine0 := bp.req.Line - lineOff
	if origLine0 < 0 {
		origLine0 = 0
	}
	origCol0 := 0
	if bp.req.Column > 0 {
		origCol0 = bp.req.Column - colOff
		if origCol0 < 0 {
			origCol0 = 0
		}
	}

	genLine0, genCol0 := origLine0, origCol0
	if sc.sm != nil {
		if gl, gc, ok := sc.sm.Generated(origLine0, origCol0); ok {
			genLine0, genCol0 = gl, gc
		}
	}

	params := map[string]any{
		"location": map[string]any{
			"scriptId":     sc.id,
			"lineNumber":   genLine0,
			"columnNumber": genCol0,
		},
	}
	opts := buildBreakpointOptions(bp.req)
	if len(opts) > 0 {
		params["options"] = opts
	}

	var result struct {
		BreakpointID   string      `json:"breakpointId"`
		ActualLocation jscLocation `json:"actualLocation"`
	}
	if err := c.Call(ctx, "Debugger.setBreakpoint", params, &result); err != nil {
		return
	}

	boundLine0, boundCol0 := result.ActualLocation.LineNumber, result.ActualLocation.ColumnNumber
	if sc.sm != nil {
		if _, ol, oc, ok := sc.sm.Original(boundLine0, boundCol0); ok {
			boundLine0, boundCol0 = ol, oc
		}
	}

	s.mu.Lock()
	bp.jscID = result.BreakpointID
	bp.verified = true
	bp.boundLine0 = boundLine0
	bp.boundCol0 = boundCol0
	if result.BreakpointID != "" {
		s.boundBPByJSCID[result.BreakpointID] = bp
	}
	src := s.scriptSourceLocked(sc)
	s.mu.Unlock()

	if notify {
		_ = s.conn.SendEvent("breakpoint", dap.BreakpointEventBody{
			Reason: "changed",
			Breakpoint: dap.Breakpoint{
				ID:       bp.id,
				Verified: true,
				Source:   &src,
				Line:     boundLine0 + lineOff,
				Column:   boundCol0 + colOff,
			},
		})
	}
}

func buildBreakpointOptions(req dap.SourceBreakpoint) map[string]any {
	opts := make(map[string]any)
	if req.Condition != "" {
		opts["condition"] = req.Condition
	}
	if req.HitCondition != "" {
		if n := parseHitCondition(req.HitCondition); n > 0 {
			opts["ignoreCount"] = n
		}
	}
	if req.LogMessage != "" {
		opts["autoContinue"] = true
		opts["actions"] = []map[string]any{
			{
				"type": "evaluate",
				"data": buildLogExpression(req.LogMessage),
			},
		}
	}
	return opts
}

var hitNumRe = regexp.MustCompile(`\d+`)

// parseHitCondition converts a DAP hitCondition (e.g. "5", ">= 5", "== 3")
// into JSC's ignoreCount (number of hits to skip before stopping).
func parseHitCondition(cond string) int {
	cond = strings.TrimSpace(cond)
	m := hitNumRe.FindString(cond)
	if m == "" {
		return 0
	}
	n, err := strconv.Atoi(m)
	if err != nil || n <= 1 {
		return 0
	}
	return n - 1
}

var logExprRe = regexp.MustCompile(`\{([^{}]+)\}`)

// buildLogExpression converts a DAP logMessage such as "i={i} sum={a+b}" into
// a JS console.log template literal call.
func buildLogExpression(msg string) string {
	var b strings.Builder
	b.WriteString("console.log(`")
	last := 0
	for _, loc := range logExprRe.FindAllStringSubmatchIndex(msg, -1) {
		escapeTemplateLiteral(&b, msg[last:loc[0]])
		b.WriteString("${")
		b.WriteString(msg[loc[2]:loc[3]])
		b.WriteByte('}')
		last = loc[1]
	}
	escapeTemplateLiteral(&b, msg[last:])
	b.WriteString("`)")
	return b.String()
}

func escapeTemplateLiteral(b *strings.Builder, s string) {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' || ch == '`' || ch == '$' {
			b.WriteByte('\\')
		}
		b.WriteByte(ch)
	}
}

func (s *Session) rebindAllPendingBreakpoints(ctx context.Context) {
	c := s.getClient()
	if c == nil {
		return
	}
	type task struct {
		sc *scriptInfo
		bp *desiredBP
	}
	var tasks []task
	s.mu.Lock()
	for key, list := range s.desiredBPs {
		var sc *scriptInfo
		if strings.HasPrefix(key, "ref:") {
			if ref, err := strconv.Atoi(strings.TrimPrefix(key, "ref:")); err == nil {
				sc = s.scriptsByRef[ref]
			}
		} else {
			sc = s.scriptsByPath[key]
		}
		if sc == nil {
			continue
		}
		for _, bp := range list {
			if !bp.verified {
				tasks = append(tasks, task{sc: sc, bp: bp})
			}
		}
	}
	s.mu.Unlock()
	for _, t := range tasks {
		s.bindBreakpoint(ctx, c, t.sc, t.bp, true)
	}
}

func (s *Session) handleSetExceptionBreakpoints(raw json.RawMessage) error {
	var args dap.SetExceptionBreakpointsArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return fmt.Errorf("setExceptionBreakpoints: %w", err)
	}
	s.mu.Lock()
	s.excFilters = append([]string(nil), args.Filters...)
	connected := s.clientConnected
	s.mu.Unlock()

	if !connected {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()
	return s.applyExceptionFilters(ctx, args.Filters)
}

func (s *Session) applyExceptionFilters(ctx context.Context, filters []string) error {
	c := s.getClient()
	if c == nil {
		return nil
	}
	hasAll, hasUncaught, hasDebugger, hasAssert := false, false, false, false
	for _, f := range filters {
		switch f {
		case "all":
			hasAll = true
		case "uncaught":
			hasUncaught = true
		case "debugger":
			hasDebugger = true
		case "assert":
			hasAssert = true
		}
	}
	state := "none"
	switch {
	case hasAll:
		state = "all"
	case hasUncaught:
		state = "uncaught"
	}
	if err := c.Call(ctx, "Debugger.setPauseOnExceptions", map[string]any{"state": state}, nil); err != nil {
		return err
	}
	_ = c.Call(ctx, "Debugger.setPauseOnDebuggerStatements", map[string]any{"enabled": hasDebugger}, nil)
	_ = c.Call(ctx, "Debugger.setPauseOnAssertions", map[string]any{"enabled": hasAssert}, nil)
	return nil
}

func (s *Session) handleExceptionInfo() dap.ExceptionInfoResponseBody {
	s.mu.Lock()
	exc := s.lastException
	s.mu.Unlock()
	if exc == nil {
		return dap.ExceptionInfoResponseBody{
			ExceptionID: "Exception",
			BreakMode:   "unhandled",
		}
	}
	id := exc.ClassName
	if id == "" {
		id = exc.Type
	}
	if id == "" {
		id = "Error"
	}
	desc := formatRemoteObject(*exc)
	return dap.ExceptionInfoResponseBody{
		ExceptionID: id,
		Description: desc,
		BreakMode:   "unhandled",
		Details: &dap.ExceptionDetails{
			Message:  desc,
			TypeName: id,
		},
	}
}

func (s *Session) handleStackTrace(raw json.RawMessage) (dap.StackTraceResponseBody, error) {
	var args dap.StackTraceArguments
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &args)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	total := len(s.frames)
	start := args.StartFrame
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := total
	if args.Levels > 0 && start+args.Levels < end {
		end = start + args.Levels
	}

	out := make([]dap.StackFrame, 0, end-start)
	for _, f := range s.frames[start:end] {
		sf := dap.StackFrame{
			ID:     f.id,
			Name:   f.name,
			Line:   f.line0 + s.lineOffset,
			Column: f.col0 + s.colOffset,
		}
		if sc, ok := s.scriptsByID[f.scriptID]; ok {
			src := s.scriptSourceLocked(sc)
			sf.Source = &src
			if sc.sm != nil {
				if _, ol, oc, ok := sc.sm.Original(f.line0, f.col0); ok {
					sf.Line = ol + s.lineOffset
					sf.Column = oc + s.colOffset
				}
			}
		}
		out = append(out, sf)
	}
	return dap.StackTraceResponseBody{
		StackFrames: out,
		TotalFrames: total,
	}, nil
}

func (s *Session) handleScopes(raw json.RawMessage) (dap.ScopesResponseBody, error) {
	var args dap.ScopesArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return dap.ScopesResponseBody{}, fmt.Errorf("scopes: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	f, ok := s.frameByID[args.FrameID]
	if !ok {
		return dap.ScopesResponseBody{}, fmt.Errorf("scopes: unknown frameId %d", args.FrameID)
	}
	scopes := make([]dap.Scope, 0, len(f.scopeChain))
	for _, sc := range f.scopeChain {
		ref := 0
		if sc.Object.ObjectID != "" {
			s.nextVarRef++
			ref = s.nextVarRef
			s.varByRef[ref] = varHandle{
				frameID:     f.id,
				callFrameID: f.callFrameID,
				objectID:    sc.Object.ObjectID,
				isScope:     true,
			}
		}
		name := scopeDisplayName(sc.Type, sc.Name)
		scopes = append(scopes, dap.Scope{
			Name:               name,
			VariablesReference: ref,
			Expensive:          sc.Type == "global",
			PresentationHint:   scopeHint(sc.Type),
		})
	}
	return dap.ScopesResponseBody{Scopes: scopes}, nil
}

func scopeDisplayName(typ, name string) string {
	switch typ {
	case "local":
		return "Local"
	case "closure":
		if name != "" {
			return "Closure (" + name + ")"
		}
		return "Closure"
	case "block":
		return "Block"
	case "catch":
		return "Catch"
	case "global":
		return "Global"
	case "module":
		return "Module"
	default:
		if name != "" {
			return name
		}
		if typ == "" {
			return "Scope"
		}
		return strings.ToUpper(typ[:1]) + typ[1:]
	}
}

func scopeHint(typ string) string {
	if typ == "local" {
		return "locals"
	}
	return ""
}

func (s *Session) handleVariables(raw json.RawMessage) (dap.VariablesResponseBody, error) {
	var args dap.VariablesArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return dap.VariablesResponseBody{}, fmt.Errorf("variables: %w", err)
	}
	s.mu.Lock()
	h, ok := s.varByRef[args.VariablesReference]
	s.mu.Unlock()
	if !ok {
		return dap.VariablesResponseBody{}, fmt.Errorf("variables: unknown variablesReference %d", args.VariablesReference)
	}
	c := s.getClient()
	if c == nil {
		return dap.VariablesResponseBody{}, errors.New("variables: inspector not connected")
	}

	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	var result struct {
		Properties []jscPropertyDescriptor `json:"properties"`
	}
	if err := c.Call(ctx, "Runtime.getProperties", map[string]any{
		"objectId":        h.objectID,
		"ownProperties":   true,
		"generatePreview": true,
	}, &result); err != nil {
		return dap.VariablesResponseBody{}, err
	}

	vars := make([]dap.Variable, 0, len(result.Properties))
	for _, prop := range result.Properties {
		if prop.Value == nil {
			continue
		}
		ref := 0
		if prop.Value.ObjectID != "" && prop.Value.Type == "object" {
			s.mu.Lock()
			s.nextVarRef++
			ref = s.nextVarRef
			s.varByRef[ref] = varHandle{
				frameID:     h.frameID,
				callFrameID: h.callFrameID,
				objectID:    prop.Value.ObjectID,
			}
			s.mu.Unlock()
		}
		typ := prop.Value.Subtype
		if typ == "" {
			typ = prop.Value.Type
		}
		vars = append(vars, dap.Variable{
			Name:               prop.Name,
			Value:              formatRemoteObject(*prop.Value),
			Type:               typ,
			VariablesReference: ref,
			EvaluateName:       prop.Name,
		})
	}
	if args.Start > 0 {
		if args.Start >= len(vars) {
			vars = nil
		} else {
			vars = vars[args.Start:]
		}
	}
	if args.Count > 0 && args.Count < len(vars) {
		vars = vars[:args.Count]
	}
	return dap.VariablesResponseBody{Variables: vars}, nil
}

func (s *Session) handleEvaluate(raw json.RawMessage) (dap.EvaluateResponseBody, error) {
	var args dap.EvaluateArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return dap.EvaluateResponseBody{}, fmt.Errorf("evaluate: %w", err)
	}
	c := s.getClient()
	if c == nil {
		return dap.EvaluateResponseBody{}, errors.New("evaluate: inspector not connected")
	}

	var callFrameID string
	s.mu.Lock()
	if args.FrameID > 0 {
		if f, ok := s.frameByID[args.FrameID]; ok {
			callFrameID = f.callFrameID
		}
	} else if len(s.frames) > 0 {
		callFrameID = s.frames[0].callFrameID
	}
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	var resp struct {
		Result          jscRemoteObject `json:"result"`
		WasThrown       bool            `json:"wasThrown"`
		ExceptionDetail json.RawMessage `json:"exceptionDetails,omitempty"`
	}
	if callFrameID != "" {
		if err := c.Call(ctx, "Debugger.evaluateOnCallFrame", map[string]any{
			"callFrameId":           callFrameID,
			"expression":            args.Expression,
			"objectGroup":           "dap-eval",
			"includeCommandLineAPI": true,
			"returnByValue":         false,
			"generatePreview":       true,
		}, &resp); err != nil {
			return dap.EvaluateResponseBody{}, err
		}
	} else {
		if err := c.Call(ctx, "Runtime.evaluate", map[string]any{
			"expression":            args.Expression,
			"objectGroup":           "dap-eval",
			"includeCommandLineAPI": true,
			"returnByValue":         false,
			"generatePreview":       true,
		}, &resp); err != nil {
			return dap.EvaluateResponseBody{}, err
		}
	}

	if resp.WasThrown {
		return dap.EvaluateResponseBody{}, fmt.Errorf("evaluation failed: %s", formatRemoteObject(resp.Result))
	}
	ref := 0
	if resp.Result.ObjectID != "" && resp.Result.Type == "object" {
		s.mu.Lock()
		s.nextVarRef++
		ref = s.nextVarRef
		s.varByRef[ref] = varHandle{
			frameID:     args.FrameID,
			callFrameID: callFrameID,
			objectID:    resp.Result.ObjectID,
		}
		s.mu.Unlock()
	}
	typ := resp.Result.Subtype
	if typ == "" {
		typ = resp.Result.Type
	}
	return dap.EvaluateResponseBody{
		Result:             formatRemoteObject(resp.Result),
		Type:               typ,
		VariablesReference: ref,
	}, nil
}

func (s *Session) handleSetVariable(raw json.RawMessage) (dap.SetVariableResponseBody, error) {
	var args dap.SetVariableArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return dap.SetVariableResponseBody{}, fmt.Errorf("setVariable: %w", err)
	}
	s.mu.Lock()
	h, ok := s.varByRef[args.VariablesReference]
	s.mu.Unlock()
	if !ok {
		return dap.SetVariableResponseBody{}, fmt.Errorf("setVariable: unknown variablesReference %d", args.VariablesReference)
	}
	c := s.getClient()
	if c == nil {
		return dap.SetVariableResponseBody{}, errors.New("setVariable: inspector not connected")
	}

	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	var resultObj jscRemoteObject
	if h.isScope && h.callFrameID != "" {
		var resp struct {
			Result    jscRemoteObject `json:"result"`
			WasThrown bool            `json:"wasThrown"`
		}
		expr := fmt.Sprintf("(%s = (%s))", args.Name, args.Value)
		if err := c.Call(ctx, "Debugger.evaluateOnCallFrame", map[string]any{
			"callFrameId":     h.callFrameID,
			"expression":      expr,
			"returnByValue":   false,
			"generatePreview": true,
		}, &resp); err != nil {
			return dap.SetVariableResponseBody{}, err
		}
		if resp.WasThrown {
			return dap.SetVariableResponseBody{}, fmt.Errorf("setVariable failed: %s", formatRemoteObject(resp.Result))
		}
		resultObj = resp.Result
	} else {
		var resp struct {
			Result    jscRemoteObject `json:"result"`
			WasThrown bool            `json:"wasThrown"`
		}
		decl := fmt.Sprintf("function(k) { this[k] = (%s); return this[k]; }", args.Value)
		if err := c.Call(ctx, "Runtime.callFunctionOn", map[string]any{
			"objectId":            h.objectID,
			"functionDeclaration": decl,
			"arguments":           []map[string]any{{"value": args.Name}},
			"returnByValue":       false,
			"generatePreview":     true,
		}, &resp); err != nil {
			return dap.SetVariableResponseBody{}, err
		}
		if resp.WasThrown {
			return dap.SetVariableResponseBody{}, fmt.Errorf("setVariable failed: %s", formatRemoteObject(resp.Result))
		}
		resultObj = resp.Result
	}

	ref := 0
	if resultObj.ObjectID != "" && resultObj.Type == "object" {
		s.mu.Lock()
		s.nextVarRef++
		ref = s.nextVarRef
		s.varByRef[ref] = varHandle{
			frameID:     h.frameID,
			callFrameID: h.callFrameID,
			objectID:    resultObj.ObjectID,
		}
		s.mu.Unlock()
	}
	typ := resultObj.Subtype
	if typ == "" {
		typ = resultObj.Type
	}
	return dap.SetVariableResponseBody{
		Value:              formatRemoteObject(resultObj),
		Type:               typ,
		VariablesReference: ref,
	}, nil
}

func (s *Session) handleContinue() (dap.ContinueResponseBody, error) {
	if err := s.handleStep("Debugger.resume"); err != nil {
		return dap.ContinueResponseBody{}, err
	}
	return dap.ContinueResponseBody{AllThreadsContinued: true}, nil
}

func (s *Session) handleStep(method string) error {
	c := s.getClient()
	if c == nil {
		return errors.New("inspector not connected")
	}
	s.clearPausedState()
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()
	if err := c.Call(ctx, method, nil, nil); err != nil {
		return err
	}
	_ = s.conn.SendEvent("continued", dap.ContinuedEventBody{
		ThreadID:            mainThreadID,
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

func (s *Session) handleSource(raw json.RawMessage) (dap.SourceResponseBody, error) {
	var args dap.SourceArguments
	if err := json.Unmarshal(raw, &args); err != nil {
		return dap.SourceResponseBody{}, fmt.Errorf("source: %w", err)
	}
	ref := args.SourceReference
	if ref == 0 && args.Source != nil {
		ref = args.Source.SourceReference
	}
	if ref <= 0 {
		return dap.SourceResponseBody{}, errors.New("source: sourceReference is required")
	}
	s.mu.Lock()
	sc, ok := s.scriptsByRef[ref]
	s.mu.Unlock()
	if !ok {
		return dap.SourceResponseBody{}, fmt.Errorf("source: unknown sourceReference %d", ref)
	}
	c := s.getClient()
	if c == nil {
		return dap.SourceResponseBody{}, errors.New("source: inspector not connected")
	}
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()
	var resp struct {
		ScriptSource string `json:"scriptSource"`
	}
	if err := c.Call(ctx, "Debugger.getScriptSource", map[string]any{"scriptId": sc.id}, &resp); err != nil {
		return dap.SourceResponseBody{}, err
	}
	return dap.SourceResponseBody{
		Content:  resp.ScriptSource,
		MimeType: "application/javascript",
	}, nil
}

func (s *Session) handleLoadedSources() dap.LoadedSourcesResponseBody {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]dap.Source, 0, len(s.scriptsByID))
	for _, sc := range s.scriptsByID {
		out = append(out, s.scriptSourceLocked(sc))
	}
	return dap.LoadedSourcesResponseBody{Sources: out}
}

func (s *Session) enqueueEvent(method string, params json.RawMessage) {
	select {
	case s.evCh <- jscEvent{method: method, params: params}:
	case <-s.ctx.Done():
	}
}

func (s *Session) eventLoop() {
	defer close(s.evDone)
	for {
		select {
		case <-s.ctx.Done():
			return
		case ev := <-s.evCh:
			s.handleJSCEvent(ev.method, ev.params)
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
		if parsed, err := sourcemap.ParseSourceMapURL(ev.SourceMapURL); err == nil {
			sm = parsed
		}
	}

	normPath := ""
	if ev.URL != "" && filepath.IsAbs(ev.URL) {
		normPath = s.normalizePath(ev.URL)
	}

	var pending []*desiredBP
	var sc *scriptInfo
	s.mu.Lock()
	sc = &scriptInfo{
		id:   ev.ScriptID,
		url:  ev.URL,
		path: normPath,
		sm:   sm,
	}
	if normPath == "" {
		s.nextSourceRef++
		sc.sourceRef = s.nextSourceRef
		s.scriptsByRef[sc.sourceRef] = sc
	} else {
		s.scriptsByPath[normPath] = sc
		if realPath, err := filepath.EvalSymlinks(normPath); err == nil {
			s.scriptsByPath[filepath.Clean(realPath)] = sc
		}
		for _, bp := range s.desiredBPs[normPath] {
			if !bp.verified {
				pending = append(pending, bp)
			}
		}
		if realPath, err := filepath.EvalSymlinks(normPath); err == nil && filepath.Clean(realPath) != normPath {
			for _, bp := range s.desiredBPs[filepath.Clean(realPath)] {
				if !bp.verified {
					pending = append(pending, bp)
				}
			}
		}
	}
	s.scriptsByID[ev.ScriptID] = sc
	s.mu.Unlock()

	if len(pending) > 0 {
		c := s.getClient()
		if c != nil {
			ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
			defer cancel()
			for _, bp := range pending {
				s.bindBreakpoint(ctx, c, sc, bp, true)
			}
			s.removePlaceholder(ctx, c, normPath)
			if realPath, err := filepath.EvalSymlinks(normPath); err == nil && filepath.Clean(realPath) != normPath {
				s.removePlaceholder(ctx, c, filepath.Clean(realPath))
			}
		}
	}
}

type pausedEvent struct {
	CallFrames []jscCallFrame  `json:"callFrames"`
	Reason     string          `json:"reason"`
	Data       json.RawMessage `json:"data,omitempty"`
}

func (s *Session) handlePlaceholderPause(ev pausedEvent) bool {
	if len(ev.Data) == 0 || strings.ToLower(ev.Reason) != "breakpoint" {
		return false
	}
	var data struct {
		BreakpointID string `json:"breakpointId"`
	}
	if json.Unmarshal(ev.Data, &data) != nil || data.BreakpointID == "" {
		return false
	}
	s.mu.Lock()
	placeholderPath, ok := s.placeholderByJSCID[data.BreakpointID]
	if ok {
		delete(s.placeholderByJSCID, data.BreakpointID)
		if s.placeholderByPath[placeholderPath] == data.BreakpointID {
			delete(s.placeholderByPath, placeholderPath)
		}
	}
	s.mu.Unlock()
	if !ok {
		return false
	}

	c := s.getClient()
	if c == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(s.ctx, callTimeout)
	defer cancel()

	var sc *scriptInfo
	topLine0 := -1
	if len(ev.CallFrames) > 0 {
		topLine0 = ev.CallFrames[0].Location.LineNumber
		s.mu.Lock()
		sc = s.scriptsByID[ev.CallFrames[0].Location.ScriptID]
		s.mu.Unlock()
	}
	if sc == nil {
		s.mu.Lock()
		sc = s.scriptsByPath[placeholderPath]
		s.mu.Unlock()
	}
	if sc != nil {
		var pending []*desiredBP
		s.mu.Lock()
		for _, bp := range s.desiredBPs[placeholderPath] {
			if !bp.verified {
				pending = append(pending, bp)
			}
		}
		s.mu.Unlock()
		for _, bp := range pending {
			s.bindBreakpoint(ctx, c, sc, bp, true)
		}
		if s.hasRealBreakpointAtLine(placeholderPath, sc, topLine0) {
			return false
		}
	}
	_ = c.Call(ctx, "Debugger.resume", nil, nil)
	return true
}

func (s *Session) hasRealBreakpointAtLine(normPath string, sc *scriptInfo, line0 int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, bp := range s.desiredBPs[normPath] {
		if !bp.verified || bp.req.LogMessage != "" {
			continue
		}
		genLine0 := bp.req.Line - s.lineOffset
		if sc.sm != nil {
			if gl, _, ok := sc.sm.Generated(bp.req.Line-s.lineOffset, 0); ok {
				genLine0 = gl
			}
		}
		if genLine0 == line0 {
			return true
		}
	}
	return false
}

func (s *Session) onPaused(params json.RawMessage) {
	var ev pausedEvent
	if err := json.Unmarshal(params, &ev); err != nil {
		return
	}
	if s.handlePlaceholderPause(ev) {
		return
	}

	s.mu.Lock()
	s.frames = make([]frameInfo, 0, len(ev.CallFrames))
	s.frameByID = make(map[int]frameInfo, len(ev.CallFrames))
	s.varByRef = make(map[int]varHandle)
	s.lastException = nil

	for _, cf := range ev.CallFrames {
		s.nextFrameID++
		id := s.nextFrameID
		name := cf.FunctionName
		if name == "" {
			name = "(anonymous)"
		}
		// Ensure virtual scripts (e.g. eval/new Function) have a sourceReference.
		if _, ok := s.scriptsByID[cf.Location.ScriptID]; !ok && cf.Location.ScriptID != "" {
			s.nextSourceRef++
			sc := &scriptInfo{
				id:        cf.Location.ScriptID,
				sourceRef: s.nextSourceRef,
			}
			s.scriptsByID[sc.id] = sc
			s.scriptsByRef[sc.sourceRef] = sc
		}
		fi := frameInfo{
			id:          id,
			callFrameID: cf.CallFrameID,
			name:        name,
			scriptID:    cf.Location.ScriptID,
			line0:       cf.Location.LineNumber,
			col0:        cf.Location.ColumnNumber,
			scopeChain:  cf.ScopeChain,
		}
		s.frames = append(s.frames, fi)
		s.frameByID[id] = fi
	}

	stopOnEntry := s.stopOnEntry && !s.stoppedOnce
	s.stoppedOnce = true

	var hitIDs []int
	reason := mapStopReason(ev.Reason, stopOnEntry)
	if len(ev.Data) > 0 {
		switch strings.ToLower(ev.Reason) {
		case "breakpoint":
			var data struct {
				BreakpointID string `json:"breakpointId"`
			}
			if json.Unmarshal(ev.Data, &data) == nil && data.BreakpointID != "" {
				if bp, ok := s.boundBPByJSCID[data.BreakpointID]; ok {
					hitIDs = []int{bp.id}
				}
			}
		case "exception", "assert":
			var exc jscRemoteObject
			if json.Unmarshal(ev.Data, &exc) == nil {
				s.lastException = &exc
			}
		}
	}
	s.mu.Unlock()

	_ = s.conn.SendEvent("stopped", dap.StoppedEventBody{
		Reason:            reason,
		ThreadID:          mainThreadID,
		AllThreadsStopped: true,
		HitBreakpointIDs:  hitIDs,
	})
}

func mapStopReason(jscReason string, firstStopOnEntry bool) string {
	switch strings.ToLower(jscReason) {
	case "breakpoint":
		return "breakpoint"
	case "exception", "assert":
		return "exception"
	case "debuggerstatement":
		if firstStopOnEntry {
			return "entry"
		}
		return "pause"
	default:
		if firstStopOnEntry {
			return "entry"
		}
		return "step"
	}
}

func (s *Session) onConsoleMessage(params json.RawMessage) {
	var ev struct {
		Message struct {
			Level      string            `json:"level"`
			Text       string            `json:"text"`
			Parameters []jscRemoteObject `json:"parameters"`
		} `json:"message"`
	}
	if err := json.Unmarshal(params, &ev); err != nil {
		return
	}
	text := ev.Message.Text
	if len(ev.Message.Parameters) > 0 {
		parts := make([]string, 0, len(ev.Message.Parameters))
		for _, p := range ev.Message.Parameters {
			parts = append(parts, formatRemoteObject(p))
		}
		text = strings.Join(parts, " ")
	}
	if text == "" {
		return
	}
	cat := "console"
	if ev.Message.Level == "error" {
		cat = "stderr"
	}
	_ = s.conn.SendEvent("output", dap.OutputEventBody{
		Category: cat,
		Output:   text + "\n",
	})
}

func (s *Session) clearPausedState() {
	s.mu.Lock()
	s.frames = nil
	s.frameByID = make(map[int]frameInfo)
	s.varByRef = make(map[int]varHandle)
	s.lastException = nil
	s.mu.Unlock()
}

func (*Session) scriptSourceLocked(sc *scriptInfo) dap.Source {
	if sc.path != "" {
		return dap.Source{
			Name: filepath.Base(sc.path),
			Path: sc.path,
		}
	}
	name := sc.url
	if name == "" {
		name = fmt.Sprintf("<eval:%s>", sc.id)
	}
	return dap.Source{
		Name:            name,
		SourceReference: sc.sourceRef,
	}
}

func (s *Session) normalizePath(p string) string {
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		s.mu.Lock()
		cwd := s.cwd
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
		s.mu.Unlock()
		if c != nil {
			_ = c.Close()
		}
		if p != nil && terminateProc {
			_ = p.Close()
		}
	})
}

func formatRemoteObject(obj jscRemoteObject) string {
	switch obj.Type {
	case "undefined":
		return "undefined"
	case "string":
		if str, ok := obj.Value.(string); ok {
			return strconv.Quote(str)
		}
		if obj.Description != "" {
			return strconv.Quote(obj.Description)
		}
		return `""`
	case "boolean", "number":
		if obj.Value != nil {
			return fmt.Sprint(obj.Value)
		}
		if obj.Description != "" {
			return obj.Description
		}
		return obj.Type
	case "symbol", "bigint", "function":
		if obj.Description != "" {
			return obj.Description
		}
		return obj.Type
	case "object":
		if obj.Subtype == "null" {
			return "null"
		}
		if obj.Description != "" {
			return obj.Description
		}
		if obj.ClassName != "" {
			return obj.ClassName
		}
		return "Object"
	default:
		if obj.Description != "" {
			return obj.Description
		}
		if obj.Value != nil {
			return fmt.Sprint(obj.Value)
		}
		return obj.Type
	}
}
