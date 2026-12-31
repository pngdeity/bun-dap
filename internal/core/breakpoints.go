package core

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/pngdeity/bun-dap/internal/core/sourcemap"
	"github.com/pngdeity/bun-dap/internal/protocol"
)

// BindPlan describes a single Debugger.setBreakpoint RPC to issue to JSC.
type BindPlan struct {
	BPID     int
	ScriptID string
	GenLine0 int
	GenCol0  int
	Options  map[string]any
	Notify   bool
}

// SetBreakpointsPlan describes the JSC side effects required for a setBreakpoints call.
type SetBreakpointsPlan struct {
	RemoveJSCIDs           []string
	InstallPlaceholderPath string
	RemovePlaceholderJSCID string
	Binds                  []BindPlan
}

// ScriptParsedPlan describes breakpoint binds and placeholder removals triggered
// by a Debugger.scriptParsed event.
type ScriptParsedPlan struct {
	PendingBinds         []BindPlan
	PlaceholdersToRemove []string
}

// PlaceholderPausePlan captures the result of inspecting a Debugger.paused event
// against active and tombstoned placeholder breakpoints.
type PlaceholderPausePlan struct {
	IsPlaceholder   bool
	PlaceholderPath string
	ScriptID        string
	TopLine0        int
	PendingBinds    []BindPlan
}

// PlanSetBreakpoints replaces desired breakpoints for key and returns the exact
// JSC RPCs needed to synchronize them.
func (s *State) PlanSetBreakpoints(key string, sourceRef int, requested []protocol.SourceBreakpoint) SetBreakpointsPlan {
	var plan SetBreakpointsPlan

	for _, bp := range s.desiredBPs[key] {
		delete(s.bpByID, bp.id)
		if bp.jscID != "" {
			plan.RemoveJSCIDs = append(plan.RemoveJSCIDs, bp.jscID)
			delete(s.boundBPByJSCID, bp.jscID)
		}
	}

	newBPs := make([]*desiredBP, 0, len(requested))
	for _, req := range requested {
		s.nextBPID++
		bp := &desiredBP{
			id:  s.nextBPID,
			req: req,
		}
		newBPs = append(newBPs, bp)
		s.bpByID[bp.id] = bp
	}
	s.desiredBPs[key] = newBPs

	sc := s.lookupScript(key, sourceRef)
	if !s.clientConnected {
		return plan
	}
	if sc == nil && key != "" && !strings.HasPrefix(key, "ref:") {
		if len(newBPs) > 0 {
			if !s.HasPlaceholder(key) {
				plan.InstallPlaceholderPath = key
			}
		} else if phID, ok := s.placeholderByPath[key]; ok {
			// Delete only from placeholderByPath so placeholderByJSCID stays intact
			// as a tombstone in case Bun hits line 0 before removeBreakpoint arrives.
			delete(s.placeholderByPath, key)
			plan.RemovePlaceholderJSCID = phID
		}
		return plan
	}
	if sc != nil {
		for _, bp := range newBPs {
			plan.Binds = append(plan.Binds, s.makeBindPlan(sc, bp, false))
		}
	}
	return plan
}

// HasPlaceholder reports whether normPath currently has an active line-0 placeholder.
func (s *State) HasPlaceholder(normPath string) bool {
	_, exists := s.placeholderByPath[normPath]
	return exists
}

// RecordPlaceholderInstalled registers a line-0 placeholder breakpoint returned by JSC.
func (s *State) RecordPlaceholderInstalled(normPath, jscID string) {
	if normPath == "" || jscID == "" {
		return
	}
	s.placeholderByPath[normPath] = jscID
	s.placeholderByJSCID[jscID] = normPath
}

// RecordBreakpointBound records the resolved JSC breakpoint location for bpID.
// It returns ok=false when bpID was superseded before the RPC response arrived.
func (s *State) RecordBreakpointBound(bpID int, scriptID, jscID string, actualGenLine0, actualGenCol0 int) (protocol.BreakpointEventBody, bool) {
	bp, ok := s.bpByID[bpID]
	if !ok {
		return protocol.BreakpointEventBody{}, false
	}
	boundLine0, boundCol0 := actualGenLine0, actualGenCol0
	sc := s.scriptsByID[scriptID]
	if sc != nil && sc.sm != nil {
		if _, ol, oc, mapped := sc.sm.Original(boundLine0, boundCol0); mapped {
			boundLine0, boundCol0 = ol, oc
		}
	}

	if bp.jscID != "" && bp.jscID != jscID {
		delete(s.boundBPByJSCID, bp.jscID)
	}
	bp.jscID = jscID
	bp.verified = true
	bp.boundLine0 = boundLine0
	bp.boundCol0 = boundCol0
	if jscID != "" {
		s.boundBPByJSCID[jscID] = bp
	}

	var srcPtr *protocol.Source
	if sc != nil {
		src := scriptSource(sc)
		srcPtr = &src
	}
	return protocol.BreakpointEventBody{
		Reason: "changed",
		Breakpoint: protocol.Breakpoint{
			ID:       bp.id,
			Verified: true,
			Source:   srcPtr,
			Line:     boundLine0 + s.lineOffset,
			Column:   boundCol0 + s.colOffset,
		},
	}, true
}

// BuildSetBreakpointsResponse builds the DAP setBreakpoints response body from current state.
func (s *State) BuildSetBreakpointsResponse(key string, reqSource protocol.Source) protocol.SetBreakpointsResponseBody {
	list := s.desiredBPs[key]
	out := make([]protocol.Breakpoint, 0, len(list))
	for _, bp := range list {
		res := protocol.Breakpoint{
			ID:       bp.id,
			Verified: bp.verified,
			Line:     bp.req.Line,
			Column:   bp.req.Column,
		}
		if bp.verified {
			res.Line = bp.boundLine0 + s.lineOffset
			res.Column = bp.boundCol0 + s.colOffset
			if reqSource.Path != "" || reqSource.SourceReference > 0 {
				src := reqSource
				res.Source = &src
			}
		} else {
			res.Message = "Pending script load"
		}
		out = append(out, res)
	}
	return protocol.SetBreakpointsResponseBody{Breakpoints: out}
}

// OnScriptParsed registers a parsed script and any symlink aliases, then plans
// binding of deferred breakpoints and removal of obsolete placeholders.
func (s *State) OnScriptParsed(scriptID, url, primaryPath string, aliasPaths []string, sm *sourcemap.Map) ScriptParsedPlan {
	var plan ScriptParsedPlan
	if scriptID == "" {
		return plan
	}
	sc := &scriptInfo{
		id:   scriptID,
		url:  url,
		path: primaryPath,
		sm:   sm,
	}
	s.scriptsByID[scriptID] = sc
	if primaryPath == "" {
		s.nextSourceRef++
		sc.sourceRef = s.nextSourceRef
		s.scriptsByRef[sc.sourceRef] = sc
		return plan
	}

	paths := uniqueNonEmpty(primaryPath, aliasPaths)
	for _, p := range paths {
		s.scriptsByPath[p] = sc
	}

	seenBP := make(map[int]bool)
	for _, p := range paths {
		for _, bp := range s.desiredBPs[p] {
			if !bp.verified && !seenBP[bp.id] {
				seenBP[bp.id] = true
				plan.PendingBinds = append(plan.PendingBinds, s.makeBindPlan(sc, bp, true))
			}
		}
	}

	if len(plan.PendingBinds) > 0 {
		seenPH := make(map[string]bool)
		for _, p := range paths {
			if phID, ok := s.placeholderByPath[p]; ok {
				// Leave placeholderByJSCID intact as a tombstone until BeginPlaceholderPause
				// consumes it in case line 0 was already hit before removeBreakpoint arrives.
				delete(s.placeholderByPath, p)
				if !seenPH[phID] {
					seenPH[phID] = true
					plan.PlaceholdersToRemove = append(plan.PlaceholdersToRemove, phID)
				}
			}
		}
	}
	return plan
}

// BeginPlaceholderPause checks whether ev hit an active or tombstoned placeholder
// breakpoint and returns any pending breakpoints to bind before deciding to resume.
func (s *State) BeginPlaceholderPause(ev protocol.JSPausedEvent) PlaceholderPausePlan {
	if !strings.EqualFold(ev.Reason, "breakpoint") || ev.BreakpointID == "" {
		return PlaceholderPausePlan{}
	}
	placeholderPath, ok := s.placeholderByJSCID[ev.BreakpointID]
	if !ok {
		return PlaceholderPausePlan{}
	}
	delete(s.placeholderByJSCID, ev.BreakpointID)
	if s.placeholderByPath[placeholderPath] == ev.BreakpointID {
		delete(s.placeholderByPath, placeholderPath)
	}

	plan := PlaceholderPausePlan{
		IsPlaceholder:   true,
		PlaceholderPath: placeholderPath,
		TopLine0:        -1,
	}
	var sc *scriptInfo
	if len(ev.CallFrames) > 0 {
		plan.TopLine0 = ev.CallFrames[0].Location.LineNumber
		sc = s.scriptsByID[ev.CallFrames[0].Location.ScriptID]
	}
	if sc == nil {
		sc = s.scriptsByPath[placeholderPath]
	}
	if sc != nil {
		plan.ScriptID = sc.id
		for _, bp := range s.desiredBPs[placeholderPath] {
			if !bp.verified {
				plan.PendingBinds = append(plan.PendingBinds, s.makeBindPlan(sc, bp, true))
			}
		}
	}
	return plan
}

// ShouldResumeAfterPlaceholder reports whether execution should silently resume
// after hitting a placeholder at topLine0 (true unless a real non-logpoint BP sits there).
func (s *State) ShouldResumeAfterPlaceholder(placeholderPath, scriptID string, topLine0 int) bool {
	sc := s.scriptsByID[scriptID]
	if sc == nil {
		sc = s.scriptsByPath[placeholderPath]
	}
	if sc == nil {
		return true
	}
	for _, bp := range s.desiredBPs[placeholderPath] {
		if !bp.verified || bp.req.LogMessage != "" {
			continue
		}
		genLine0 := bp.req.Line - s.lineOffset
		if sc.sm != nil {
			if gl, _, ok := sc.sm.Generated(bp.req.Line-s.lineOffset, 0); ok {
				genLine0 = gl
			}
		}
		if genLine0 == topLine0 {
			return false
		}
	}
	return true
}

// PlanRebindPending returns bind plans for all unverified breakpoints whose
// target scripts are already loaded, ordered deterministically by source key.
func (s *State) PlanRebindPending() []BindPlan {
	keys := make([]string, 0, len(s.desiredBPs))
	for k := range s.desiredBPs {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var plans []BindPlan
	for _, key := range keys {
		sc := s.scriptByKey(key)
		if sc == nil {
			continue
		}
		for _, bp := range s.desiredBPs[key] {
			if !bp.verified {
				plans = append(plans, s.makeBindPlan(sc, bp, true))
			}
		}
	}
	return plans
}

func (s *State) makeBindPlan(sc *scriptInfo, bp *desiredBP, notify bool) BindPlan {
	origLine0 := bp.req.Line - s.lineOffset
	if origLine0 < 0 {
		origLine0 = 0
	}
	origCol0 := 0
	if bp.req.Column > 0 {
		origCol0 = bp.req.Column - s.colOffset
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
	return BindPlan{
		BPID:     bp.id,
		ScriptID: sc.id,
		GenLine0: genLine0,
		GenCol0:  genCol0,
		Options:  BuildBreakpointOptions(bp.req),
		Notify:   notify,
	}
}

// BuildBreakpointOptions converts DAP breakpoint qualifiers into JSC setBreakpoint options.
func BuildBreakpointOptions(req protocol.SourceBreakpoint) map[string]any {
	opts := make(map[string]any)
	if req.Condition != "" {
		opts["condition"] = req.Condition
	}
	if req.HitCondition != "" {
		if n := ParseHitCondition(req.HitCondition); n > 0 {
			opts["ignoreCount"] = n
		}
	}
	if req.LogMessage != "" {
		opts["autoContinue"] = true
		opts["actions"] = []map[string]any{
			{
				"type": "evaluate",
				"data": BuildLogExpression(req.LogMessage),
			},
		}
	}
	return opts
}

var hitNumRe = regexp.MustCompile(`\d+`)

// ParseHitCondition converts a DAP hitCondition (e.g. "5", ">= 5", "== 3")
// into JSC's ignoreCount (number of hits to skip before stopping).
func ParseHitCondition(cond string) int {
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

// BuildLogExpression converts a DAP logMessage such as "i={i} sum={a+b}" into
// a JS console.log template literal call.
func BuildLogExpression(msg string) string {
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

func uniqueNonEmpty(primary string, aliases []string) []string {
	out := make([]string, 0, 1+len(aliases))
	seen := make(map[string]bool, 1+len(aliases))
	if primary != "" {
		out = append(out, primary)
		seen[primary] = true
	}
	for _, a := range aliases {
		if a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}
