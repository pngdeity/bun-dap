package core

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/pngdeity/bun-dap/internal/protocol"
)

// EvaluatePlan describes the JSC call context for a DAP evaluate request.
type EvaluatePlan struct {
	FrameID     int
	CallFrameID string
	Expression  string
}

// SetVariablePlan describes the JSC mutation command for a DAP setVariable request.
type SetVariablePlan struct {
	Handle              VarHandle
	UseCallFrame        bool
	Expression          string
	FunctionDeclaration string
	PropertyName        string
}

// ApplyPaused replaces paused frame/variable state, registers unseen virtual
// scripts, advances pauseEpoch, and returns the DAP stopped event body.
func (s *State) ApplyPaused(ev protocol.JSPausedEvent) protocol.StoppedEventBody {
	s.frames = make([]frameInfo, 0, len(ev.CallFrames))
	s.frameByID = make(map[int]frameInfo, len(ev.CallFrames))
	s.varByRef = make(map[int]VarHandle)
	s.lastException = nil
	s.paused = true
	s.pauseEpoch++

	for _, cf := range ev.CallFrames {
		s.nextFrameID++
		id := s.nextFrameID
		name := cf.FunctionName
		if name == "" {
			name = "(anonymous)"
		}
		// Ensure virtual scripts (e.g. eval / new Function) receive a sourceReference.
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

	firstStopOnEntry := s.stopOnEntry && !s.stoppedOnce
	s.stoppedOnce = true

	var hitIDs []int
	reason := MapStopReason(ev.Reason, firstStopOnEntry)
	switch strings.ToLower(ev.Reason) {
	case "breakpoint":
		if ev.BreakpointID != "" {
			if bp, ok := s.boundBPByJSCID[ev.BreakpointID]; ok {
				hitIDs = []int{bp.id}
			}
		}
	case "exception", "assert":
		if ev.Exception != nil {
			exc := *ev.Exception
			s.lastException = &exc
		}
	}

	return protocol.StoppedEventBody{
		Reason:            reason,
		ThreadID:          MainThreadID,
		AllThreadsStopped: true,
		HitBreakpointIDs:  hitIDs,
	}
}

// StackTrace returns the sliced, source-mapped DAP stack trace for the current pause.
func (s *State) StackTrace(args protocol.StackTraceArguments) protocol.StackTraceResponseBody {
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

	out := make([]protocol.StackFrame, 0, end-start)
	for _, f := range s.frames[start:end] {
		sf := protocol.StackFrame{
			ID:     f.id,
			Name:   f.name,
			Line:   f.line0 + s.lineOffset,
			Column: f.col0 + s.colOffset,
		}
		if sc, ok := s.scriptsByID[f.scriptID]; ok {
			src := scriptSource(sc)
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
	return protocol.StackTraceResponseBody{
		StackFrames: out,
		TotalFrames: total,
	}
}

// Scopes allocates variable handles for frameID's scope chain and returns DAP scopes.
func (s *State) Scopes(frameID int) (protocol.ScopesResponseBody, error) {
	f, ok := s.frameByID[frameID]
	if !ok {
		return protocol.ScopesResponseBody{}, fmt.Errorf("scopes: unknown frameId %d", frameID)
	}
	scopes := make([]protocol.Scope, 0, len(f.scopeChain))
	for _, sc := range f.scopeChain {
		ref := 0
		if sc.Object.ObjectID != "" {
			s.nextVarRef++
			ref = s.nextVarRef
			s.varByRef[ref] = VarHandle{
				FrameID:     f.id,
				CallFrameID: f.callFrameID,
				ObjectID:    sc.Object.ObjectID,
				IsScope:     true,
			}
		}
		scopes = append(scopes, protocol.Scope{
			Name:               scopeDisplayName(sc.Type, sc.Name),
			VariablesReference: ref,
			Expensive:          sc.Type == "global",
			PresentationHint:   scopeHint(sc.Type),
		})
	}
	return protocol.ScopesResponseBody{Scopes: scopes}, nil
}

// LookupVar resolves a live variablesReference handle in the current pause epoch.
func (s *State) LookupVar(varRef int) (VarHandle, bool) {
	h, ok := s.varByRef[varRef]
	return h, ok
}

// BuildVariablesResponse converts JSC property descriptors into DAP variables,
// allocating child handles for expandable objects and applying start/count slicing.
func (s *State) BuildVariablesResponse(h VarHandle, props []protocol.JSPropertyDescriptor, start, count int) protocol.VariablesResponseBody {
	vars := make([]protocol.Variable, 0, len(props))
	for _, prop := range props {
		if prop.Value == nil {
			continue
		}
		ref := s.registerObjectRef(h.FrameID, h.CallFrameID, *prop.Value)
		vars = append(vars, protocol.Variable{
			Name:               prop.Name,
			Value:              FormatRemoteObject(*prop.Value),
			Type:               objectType(*prop.Value),
			VariablesReference: ref,
			EvaluateName:       prop.Name,
		})
	}
	if start > 0 {
		if start >= len(vars) {
			vars = nil
		} else {
			vars = vars[start:]
		}
	}
	if count > 0 && count < len(vars) {
		vars = vars[:count]
	}
	return protocol.VariablesResponseBody{Variables: vars}
}

// PlanEvaluate resolves the target call frame (or global runtime) for args.
func (s *State) PlanEvaluate(args protocol.EvaluateArguments) EvaluatePlan {
	plan := EvaluatePlan{
		FrameID:    args.FrameID,
		Expression: args.Expression,
	}
	if args.FrameID > 0 {
		if f, ok := s.frameByID[args.FrameID]; ok {
			plan.CallFrameID = f.callFrameID
		}
	} else if len(s.frames) > 0 {
		plan.CallFrameID = s.frames[0].callFrameID
	}
	return plan
}

// RecordEvaluateResult formats a JSC evaluation result and registers a variable
// handle when the result is an expandable object.
func (s *State) RecordEvaluateResult(plan EvaluatePlan, res protocol.JSEvaluateResult) (protocol.EvaluateResponseBody, error) {
	if res.WasThrown {
		return protocol.EvaluateResponseBody{}, fmt.Errorf("evaluation failed: %s", FormatRemoteObject(res.Result))
	}
	ref := s.registerObjectRef(plan.FrameID, plan.CallFrameID, res.Result)
	return protocol.EvaluateResponseBody{
		Result:             FormatRemoteObject(res.Result),
		Type:               objectType(res.Result),
		VariablesReference: ref,
	}, nil
}

// PlanSetVariable validates args.VariablesReference and constructs the JSC mutation command.
func (s *State) PlanSetVariable(args protocol.SetVariableArguments) (SetVariablePlan, error) {
	h, ok := s.varByRef[args.VariablesReference]
	if !ok {
		return SetVariablePlan{}, fmt.Errorf("setVariable: unknown variablesReference %d", args.VariablesReference)
	}
	if h.IsScope && h.CallFrameID != "" {
		return SetVariablePlan{
			Handle:       h,
			UseCallFrame: true,
			Expression:   fmt.Sprintf("(%s = (%s))", args.Name, args.Value),
			PropertyName: args.Name,
		}, nil
	}
	return SetVariablePlan{
		Handle:              h,
		UseCallFrame:        false,
		FunctionDeclaration: fmt.Sprintf("function(k) { this[k] = (%s); return this[k]; }", args.Value),
		PropertyName:        args.Name,
	}, nil
}

// RecordSetVariableResult formats a JSC mutation result and registers a child
// handle when the new value is an expandable object.
func (s *State) RecordSetVariableResult(plan SetVariablePlan, res protocol.JSEvaluateResult) (protocol.SetVariableResponseBody, error) {
	if res.WasThrown {
		return protocol.SetVariableResponseBody{}, fmt.Errorf("setVariable failed: %s", FormatRemoteObject(res.Result))
	}
	ref := s.registerObjectRef(plan.Handle.FrameID, plan.Handle.CallFrameID, res.Result)
	return protocol.SetVariableResponseBody{
		Value:              FormatRemoteObject(res.Result),
		Type:               objectType(res.Result),
		VariablesReference: ref,
	}, nil
}

func (s *State) registerObjectRef(frameID int, callFrameID string, obj protocol.JSRemoteObject) int {
	if obj.ObjectID == "" || obj.Type != "object" {
		return 0
	}
	s.nextVarRef++
	ref := s.nextVarRef
	s.varByRef[ref] = VarHandle{
		FrameID:     frameID,
		CallFrameID: callFrameID,
		ObjectID:    obj.ObjectID,
	}
	return ref
}

// MapStopReason maps a JSC pause reason to its DAP stopped event reason.
func MapStopReason(jscReason string, firstStopOnEntry bool) string {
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

// FormatConsoleMessage converts a JSC Console.messageAdded payload into a DAP
// output event body. It returns ok=false when the formatted text is empty.
func FormatConsoleMessage(msg protocol.JSConsoleMessage) (protocol.OutputEventBody, bool) {
	text := msg.Text
	if len(msg.Parameters) > 0 {
		parts := make([]string, 0, len(msg.Parameters))
		for _, p := range msg.Parameters {
			parts = append(parts, FormatRemoteObject(p))
		}
		text = strings.Join(parts, " ")
	}
	if text == "" {
		return protocol.OutputEventBody{}, false
	}
	cat := "console"
	if msg.Level == "error" {
		cat = "stderr"
	}
	return protocol.OutputEventBody{
		Category: cat,
		Output:   text + "\n",
	}, true
}

// FormatRemoteObject renders a JSC RemoteObject as a concise display string.
func FormatRemoteObject(obj protocol.JSRemoteObject) string {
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
	case "boolean":
		if obj.Value != nil {
			return fmt.Sprint(obj.Value)
		}
		if obj.Description != "" {
			return obj.Description
		}
		return obj.Type
	case "number":
		if obj.Description != "" {
			return obj.Description
		}
		if f, ok := obj.Value.(float64); ok {
			const maxSafeInt = 9007199254740991 // 2^53 - 1
			if f >= -maxSafeInt && f <= maxSafeInt && float64(int64(f)) == f {
				return strconv.FormatInt(int64(f), 10)
			}
			return strconv.FormatFloat(f, 'g', -1, 64)
		}
		if obj.Value != nil {
			return fmt.Sprint(obj.Value)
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

func objectType(obj protocol.JSRemoteObject) string {
	if obj.Subtype != "" {
		return obj.Subtype
	}
	return obj.Type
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
