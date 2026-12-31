package protocol

// JSLocation represents a 0-based script location in JSC's Inspector Protocol.
type JSLocation struct {
	ScriptID     string `json:"scriptId"`
	LineNumber   int    `json:"lineNumber"`
	ColumnNumber int    `json:"columnNumber"`
}

// JSScope describes a lexical or global scope attached to a JSC call frame.
type JSScope struct {
	Type   string         `json:"type"`
	Name   string         `json:"name,omitempty"`
	Object JSRemoteObject `json:"object"`
}

// JSCallFrame represents one frame from JSC's Debugger.paused event.
type JSCallFrame struct {
	CallFrameID  string     `json:"callFrameId"`
	FunctionName string     `json:"functionName"`
	Location     JSLocation `json:"location"`
	ScopeChain   []JSScope  `json:"scopeChain"`
}

// JSRemoteObject describes a value or handle returned by JSC's Runtime/Debugger domains.
type JSRemoteObject struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype,omitempty"`
	ClassName   string `json:"className,omitempty"`
	Value       any    `json:"value,omitempty"`
	Description string `json:"description,omitempty"`
	ObjectID    string `json:"objectId,omitempty"`
}

// JSPropertyDescriptor describes an object property returned by Runtime.getProperties.
type JSPropertyDescriptor struct {
	Name  string          `json:"name"`
	Value *JSRemoteObject `json:"value,omitempty"`
	Get   *JSRemoteObject `json:"get,omitempty"`
}

// JSEvaluateResult holds the decoded result of a JSC evaluation or property mutation.
type JSEvaluateResult struct {
	Result    JSRemoteObject `json:"result"`
	WasThrown bool           `json:"wasThrown"`
}

// JSPausedEvent is the decoded form of JSC's Debugger.paused event.
// The shell decodes the raw event data field into BreakpointID or Exception
// before passing this value into the pure core.
type JSPausedEvent struct {
	CallFrames   []JSCallFrame
	Reason       string
	BreakpointID string
	Exception    *JSRemoteObject
}

// JSConsoleMessage represents a decoded Console.messageAdded payload.
type JSConsoleMessage struct {
	Level      string           `json:"level"`
	Text       string           `json:"text"`
	Parameters []JSRemoteObject `json:"parameters"`
}
