// Package core implements the pure Functional Core state machine for bun-dap.
//
// Every function in this package is pure: it performs no I/O, holds no locks,
// reads no clock, decodes no JSON, and makes no OS path or symlink calls.
// Purity across internal/core/... and internal/protocol/... is enforced
// mechanically by purity_test.go.
package core

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/pngdeity/bun-dap/internal/core/sourcemap"
	"github.com/pngdeity/bun-dap/internal/protocol"
)

// MainThreadID is the single DAP thread identifier exposed for Bun's main event loop.
const MainThreadID = 1

type scriptInfo struct {
	id        string
	url       string
	path      string // canonical absolute path if file-backed
	sourceRef int
	sm        *sourcemap.Map
}

type desiredBP struct {
	id         int
	req        protocol.SourceBreakpoint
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
	scopeChain  []protocol.JSScope
}

// VarHandle identifies a live expandable scope or object in the current pause epoch.
type VarHandle struct {
	FrameID     int
	CallFrameID string
	ObjectID    string
	IsScope     bool
}

// ExceptionFilterPlan captures the JSC exception pause settings derived from DAP filters.
type ExceptionFilterPlan struct {
	State              string
	DebuggerStatements bool
	Assertions         bool
}

// ConfigurationDonePlan describes the side effects required to complete DAP configurationDone.
type ConfigurationDonePlan struct {
	BreakpointsActive     bool
	ApplyExceptionFilters bool
	ExceptionFilters      ExceptionFilterPlan
	PlaceholdersToInstall []string
}

// State holds the complete deterministic session state for bun-dap.
// It is not concurrency-safe; the imperative shell owns synchronization.
type State struct {
	lineOffset      int
	colOffset       int
	clientConnected bool
	configDone      bool
	isLaunch        bool
	stopOnEntry     bool
	stoppedOnce     bool
	noDebug         bool
	paused          bool
	cwd             string
	excFilters      []string

	nextBPID      int
	nextSourceRef int
	nextFrameID   int
	nextVarRef    int
	pauseEpoch    uint64

	scriptsByID        map[string]*scriptInfo
	scriptsByPath      map[string]*scriptInfo
	scriptsByRef       map[int]*scriptInfo
	desiredBPs         map[string][]*desiredBP
	bpByID             map[int]*desiredBP
	boundBPByJSCID     map[string]*desiredBP
	placeholderByPath  map[string]string
	placeholderByJSCID map[string]string

	frames        []frameInfo
	frameByID     map[int]frameInfo
	varByRef      map[int]VarHandle
	lastException *protocol.JSRemoteObject
}

// NewState creates a fresh session state with DAP's default 1-based coordinates.
func NewState() *State {
	return &State{
		lineOffset:         1,
		colOffset:          1,
		excFilters:         []string{"debugger"},
		scriptsByID:        make(map[string]*scriptInfo),
		scriptsByPath:      make(map[string]*scriptInfo),
		scriptsByRef:       make(map[int]*scriptInfo),
		desiredBPs:         make(map[string][]*desiredBP),
		bpByID:             make(map[int]*desiredBP),
		boundBPByJSCID:     make(map[string]*desiredBP),
		placeholderByPath:  make(map[string]string),
		placeholderByJSCID: make(map[string]string),
		frameByID:          make(map[int]frameInfo),
		varByRef:           make(map[int]VarHandle),
	}
}

// Initialize records client coordinate offsets and returns advertised DAP capabilities.
func (s *State) Initialize(args protocol.InitializeArguments) protocol.Capabilities {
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
	return protocol.Capabilities{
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
		ExceptionBreakpointFilters: []protocol.ExceptionBreakpointsFilter{
			{Filter: "all", Label: "All Exceptions", Description: "Break on all thrown errors, even if caught."},
			{Filter: "uncaught", Label: "Uncaught Exceptions", Description: "Break only on uncaught exceptions and rejections."},
			{Filter: "debugger", Label: "Debugger Statements", Default: true, Description: "Break on `debugger` statements."},
			{Filter: "assert", Label: "Assertion Failures", Description: "Break on failed assertions."},
		},
	}
}

// BeginLaunch validates launch arguments and updates session launch state.
func (s *State) BeginLaunch(args protocol.LaunchArguments) error {
	if args.Program == "" && len(args.RuntimeArgs) == 0 {
		return errors.New("launch: program or runtimeArgs is required")
	}
	s.isLaunch = true
	s.stopOnEntry = args.StopOnEntry
	s.noDebug = args.NoDebug
	s.cwd = args.Cwd
	return nil
}

// LaunchProcessName returns the display name emitted in the DAP process event.
func (*State) LaunchProcessName(args protocol.LaunchArguments) string {
	if args.Program != "" {
		return args.Program
	}
	return strings.Join(args.RuntimeArgs, " ")
}

// PlanAttach updates session attach state and returns the resolved WebSocket URL.
func (s *State) PlanAttach(args protocol.AttachArguments) string {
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
	s.isLaunch = false
	s.stopOnEntry = args.StopOnEntry
	s.noDebug = args.NoDebug
	return wsURL
}

// SetConnected records whether the JSC inspector client is currently connected.
func (s *State) SetConnected(connected bool) {
	s.clientConnected = connected
}

// IsConnected reports whether the JSC inspector client is connected.
func (s *State) IsConnected() bool {
	return s.clientConnected
}

// IsLaunch reports whether the current session launched its debuggee process.
func (s *State) IsLaunch() bool {
	return s.isLaunch
}

// Cwd returns the configured working directory for the session.
func (s *State) Cwd() string {
	return s.cwd
}

// PauseEpoch returns the monotonically increasing pause generation counter.
func (s *State) PauseEpoch() uint64 {
	return s.pauseEpoch
}

// PlanConfigurationDone marks configuration complete and computes pending setup actions.
func (s *State) PlanConfigurationDone() ConfigurationDonePlan {
	s.configDone = true
	plan := ConfigurationDonePlan{
		BreakpointsActive: !s.noDebug,
	}
	if len(s.excFilters) > 0 {
		plan.ApplyExceptionFilters = true
		plan.ExceptionFilters = BuildExceptionFilterPlan(s.excFilters)
	}
	if s.stopOnEntry {
		plan.ApplyExceptionFilters = true
		if plan.ExceptionFilters.State == "" {
			plan.ExceptionFilters.State = "none"
		}
		plan.ExceptionFilters.DebuggerStatements = true
	}
	for path, list := range s.desiredBPs {
		if len(list) == 0 || strings.HasPrefix(path, "ref:") {
			continue
		}
		if _, loaded := s.scriptsByPath[path]; !loaded {
			if _, hasPH := s.placeholderByPath[path]; !hasPH {
				plan.PlaceholdersToInstall = append(plan.PlaceholdersToInstall, path)
			}
		}
	}
	sort.Strings(plan.PlaceholdersToInstall)
	return plan
}

// ShouldTerminateOnDisconnect decides whether disconnecting terminates the debuggee.
func (s *State) ShouldTerminateOnDisconnect(args protocol.DisconnectArguments) bool {
	if args.TerminateDebuggee != nil {
		return *args.TerminateDebuggee
	}
	return s.isLaunch
}

// Threads returns the single main thread descriptor for Bun.
func (*State) Threads() protocol.ThreadsResponseBody {
	return protocol.ThreadsResponseBody{
		Threads: []protocol.Thread{{ID: MainThreadID, Name: "main"}},
	}
}

// SetExceptionBreakpoints stores the active filters and returns whether the shell
// should apply them immediately to a connected inspector.
func (s *State) SetExceptionBreakpoints(filters []string) (bool, ExceptionFilterPlan) {
	s.excFilters = append([]string(nil), filters...)
	return s.clientConnected, BuildExceptionFilterPlan(filters)
}

// BuildExceptionFilterPlan translates DAP exception breakpoint filters into JSC settings.
func BuildExceptionFilterPlan(filters []string) ExceptionFilterPlan {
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
	return ExceptionFilterPlan{
		State:              state,
		DebuggerStatements: hasDebugger,
		Assertions:         hasAssert,
	}
}

// ExceptionInfo returns DAP exception metadata for the most recent exception pause.
func (s *State) ExceptionInfo() protocol.ExceptionInfoResponseBody {
	if s.lastException == nil {
		return protocol.ExceptionInfoResponseBody{
			ExceptionID: "Exception",
			BreakMode:   "unhandled",
		}
	}
	id := s.lastException.ClassName
	if id == "" {
		id = s.lastException.Type
	}
	if id == "" {
		id = "Error"
	}
	desc := FormatRemoteObject(*s.lastException)
	return protocol.ExceptionInfoResponseBody{
		ExceptionID: id,
		Description: desc,
		BreakMode:   "unhandled",
		Details: &protocol.ExceptionDetails{
			Message:  desc,
			TypeName: id,
		},
	}
}

// ClearPausedState discards ephemeral frame, variable, and exception state while
// advancing pauseEpoch. Monotonic ID counters are never reset.
func (s *State) ClearPausedState() {
	s.frames = nil
	s.frameByID = make(map[int]frameInfo)
	s.varByRef = make(map[int]VarHandle)
	s.lastException = nil
	s.paused = false
	s.pauseEpoch++
}

// ResolveSourceScriptID maps a DAP source request's sourceReference to a JSC scriptId.
func (s *State) ResolveSourceScriptID(args protocol.SourceArguments) (string, error) {
	ref := args.SourceReference
	if ref == 0 && args.Source != nil {
		ref = args.Source.SourceReference
	}
	if ref <= 0 {
		return "", errors.New("source: sourceReference is required")
	}
	sc, ok := s.scriptsByRef[ref]
	if !ok {
		return "", fmt.Errorf("source: unknown sourceReference %d", ref)
	}
	return sc.id, nil
}

// LoadedSources returns all known scripts in deterministic order.
func (s *State) LoadedSources() protocol.LoadedSourcesResponseBody {
	out := make([]protocol.Source, 0, len(s.scriptsByID))
	for _, sc := range s.scriptsByID {
		out = append(out, scriptSource(sc))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].SourceReference != out[j].SourceReference {
			return out[i].SourceReference < out[j].SourceReference
		}
		return out[i].Name < out[j].Name
	})
	return protocol.LoadedSourcesResponseBody{Sources: out}
}

func (s *State) lookupScript(key string, sourceRef int) *scriptInfo {
	if sourceRef > 0 {
		if sc, ok := s.scriptsByRef[sourceRef]; ok {
			return sc
		}
	}
	if sc, ok := s.scriptsByPath[key]; ok {
		return sc
	}
	return nil
}

func (s *State) scriptByKey(key string) *scriptInfo {
	if strings.HasPrefix(key, "ref:") {
		if ref, err := strconv.Atoi(strings.TrimPrefix(key, "ref:")); err == nil {
			return s.scriptsByRef[ref]
		}
		return nil
	}
	return s.scriptsByPath[key]
}

func scriptSource(sc *scriptInfo) protocol.Source {
	if sc.path != "" {
		return protocol.Source{
			Name: baseName(sc.path),
			Path: sc.path,
		}
	}
	name := sc.url
	if name == "" {
		name = fmt.Sprintf("<eval:%s>", sc.id)
	}
	return protocol.Source{
		Name:            name,
		SourceReference: sc.sourceRef,
	}
}

func baseName(p string) string {
	p = strings.TrimRight(p, `/\`)
	if p == "" {
		return ""
	}
	if idx := strings.LastIndexAny(p, `/\`); idx >= 0 {
		return p[idx+1:]
	}
	return p
}
