// Package protocol defines pure DAP and JSC Inspector data transfer types
// with zero I/O dependencies.
package protocol

// InitializeArguments captures DAP initialize request arguments.
type InitializeArguments struct {
	ClientID                         string `json:"clientID,omitempty"`
	ClientName                       string `json:"clientName,omitempty"`
	AdapterID                        string `json:"adapterID,omitempty"`
	LinesStartAt1                    *bool  `json:"linesStartAt1,omitempty"`
	ColumnsStartAt1                  *bool  `json:"columnsStartAt1,omitempty"`
	SupportsConfigurationDoneRequest bool   `json:"supportsConfigurationDoneRequest,omitempty"`
}

// ExceptionBreakpointsFilter describes an exception filter offered by the adapter.
type ExceptionBreakpointsFilter struct {
	Filter               string `json:"filter"`
	Label                string `json:"label"`
	Description          string `json:"description,omitempty"`
	Default              bool   `json:"default,omitempty"`
	SupportsCondition    bool   `json:"supportsCondition,omitempty"`
	ConditionDescription string `json:"conditionDescription,omitempty"`
}

// Capabilities describes the DAP capabilities advertised by bun-dap.
type Capabilities struct {
	SupportsConfigurationDoneRequest  bool                         `json:"supportsConfigurationDoneRequest"`
	SupportsConditionalBreakpoints    bool                         `json:"supportsConditionalBreakpoints"`
	SupportsHitConditionalBreakpoints bool                         `json:"supportsHitConditionalBreakpoints"`
	SupportsEvaluateForHovers         bool                         `json:"supportsEvaluateForHovers"`
	SupportsSetVariable               bool                         `json:"supportsSetVariable"`
	SupportsExceptionInfoRequest      bool                         `json:"supportsExceptionInfoRequest"`
	SupportsTerminateRequest          bool                         `json:"supportsTerminateRequest"`
	SupportTerminateDebuggee          bool                         `json:"supportTerminateDebuggee"`
	SupportsLoadedSourcesRequest      bool                         `json:"supportsLoadedSourcesRequest"`
	SupportsLogPoints                 bool                         `json:"supportsLogPoints"`
	ExceptionBreakpointFilters        []ExceptionBreakpointsFilter `json:"exceptionBreakpointFilters,omitempty"`
}

// LaunchArguments captures DAP launch arguments for Bun.
type LaunchArguments struct {
	Runtime     string            `json:"runtime,omitempty"`
	RuntimeArgs []string          `json:"runtimeArgs,omitempty"`
	Program     string            `json:"program,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	StrictEnv   bool              `json:"strictEnv,omitempty"`
	Mode        string            `json:"mode,omitempty"`
	StopOnEntry bool              `json:"stopOnEntry,omitempty"`
	NoDebug     bool              `json:"noDebug,omitempty"`
}

// AttachArguments captures DAP attach arguments for Bun.
type AttachArguments struct {
	URL         string `json:"url,omitempty"`
	Host        string `json:"host,omitempty"`
	Port        int    `json:"port,omitempty"`
	StopOnEntry bool   `json:"stopOnEntry,omitempty"`
	NoDebug     bool   `json:"noDebug,omitempty"`
}

// DisconnectArguments captures DAP disconnect arguments.
type DisconnectArguments struct {
	TerminateDebuggee *bool `json:"terminateDebuggee,omitempty"`
}

// Source represents a DAP source file or virtual script.
type Source struct {
	Name             string `json:"name,omitempty"`
	Path             string `json:"path,omitempty"`
	SourceReference  int    `json:"sourceReference,omitempty"`
	PresentationHint string `json:"presentationHint,omitempty"`
}

// SourceBreakpoint represents a requested breakpoint in a source.
type SourceBreakpoint struct {
	Line         int    `json:"line"`
	Column       int    `json:"column,omitempty"`
	Condition    string `json:"condition,omitempty"`
	HitCondition string `json:"hitCondition,omitempty"`
	LogMessage   string `json:"logMessage,omitempty"`
}

// SetBreakpointsArguments captures DAP setBreakpoints arguments.
type SetBreakpointsArguments struct {
	Source         Source             `json:"source"`
	Breakpoints    []SourceBreakpoint `json:"breakpoints,omitempty"`
	SourceModified bool               `json:"sourceModified,omitempty"`
}

// Breakpoint represents a resolved or pending DAP breakpoint.
type Breakpoint struct {
	ID       int     `json:"id,omitempty"`
	Verified bool    `json:"verified"`
	Message  string  `json:"message,omitempty"`
	Source   *Source `json:"source,omitempty"`
	Line     int     `json:"line,omitempty"`
	Column   int     `json:"column,omitempty"`
}

// SetBreakpointsResponseBody is returned from setBreakpoints.
type SetBreakpointsResponseBody struct {
	Breakpoints []Breakpoint `json:"breakpoints"`
}

// SetExceptionBreakpointsArguments captures DAP setExceptionBreakpoints arguments.
type SetExceptionBreakpointsArguments struct {
	Filters []string `json:"filters"`
}

// ExceptionInfoArguments captures DAP exceptionInfo arguments.
type ExceptionInfoArguments struct {
	ThreadID int `json:"threadId"`
}

// ExceptionDetails holds exception stack and message metadata.
type ExceptionDetails struct {
	Message    string `json:"message,omitempty"`
	TypeName   string `json:"typeName,omitempty"`
	StackTrace string `json:"stackTrace,omitempty"`
}

// ExceptionInfoResponseBody is returned from exceptionInfo.
type ExceptionInfoResponseBody struct {
	ExceptionID string            `json:"exceptionId"`
	Description string            `json:"description,omitempty"`
	BreakMode   string            `json:"breakMode"`
	Details     *ExceptionDetails `json:"details,omitempty"`
}

// Thread describes a single execution thread.
type Thread struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// ThreadsResponseBody is returned from threads.
type ThreadsResponseBody struct {
	Threads []Thread `json:"threads"`
}

// StackTraceArguments captures DAP stackTrace arguments.
type StackTraceArguments struct {
	ThreadID   int `json:"threadId"`
	StartFrame int `json:"startFrame,omitempty"`
	Levels     int `json:"levels,omitempty"`
}

// StackFrame represents one frame in a call stack.
type StackFrame struct {
	ID     int     `json:"id"`
	Name   string  `json:"name"`
	Source *Source `json:"source,omitempty"`
	Line   int     `json:"line"`
	Column int     `json:"column"`
}

// StackTraceResponseBody is returned from stackTrace.
type StackTraceResponseBody struct {
	StackFrames []StackFrame `json:"stackFrames"`
	TotalFrames int          `json:"totalFrames"`
}

// ScopesArguments captures DAP scopes arguments.
type ScopesArguments struct {
	FrameID int `json:"frameId"`
}

// Scope describes a variable scope attached to a stack frame.
type Scope struct {
	Name               string `json:"name"`
	VariablesReference int    `json:"variablesReference"`
	Expensive          bool   `json:"expensive"`
	PresentationHint   string `json:"presentationHint,omitempty"`
}

// ScopesResponseBody is returned from scopes.
type ScopesResponseBody struct {
	Scopes []Scope `json:"scopes"`
}

// VariablesArguments captures DAP variables arguments.
type VariablesArguments struct {
	VariablesReference int `json:"variablesReference"`
	Start              int `json:"start,omitempty"`
	Count              int `json:"count,omitempty"`
}

// Variable describes a variable entry returned from variables.
type Variable struct {
	Name               string `json:"name"`
	Value              string `json:"value"`
	Type               string `json:"type,omitempty"`
	VariablesReference int    `json:"variablesReference"`
	EvaluateName       string `json:"evaluateName,omitempty"`
}

// VariablesResponseBody is returned from variables.
type VariablesResponseBody struct {
	Variables []Variable `json:"variables"`
}

// EvaluateArguments captures DAP evaluate arguments.
type EvaluateArguments struct {
	Expression string `json:"expression"`
	FrameID    int    `json:"frameId,omitempty"`
	Context    string `json:"context,omitempty"`
}

// EvaluateResponseBody is returned from evaluate.
type EvaluateResponseBody struct {
	Result             string `json:"result"`
	Type               string `json:"type,omitempty"`
	VariablesReference int    `json:"variablesReference"`
}

// SetVariableArguments captures DAP setVariable arguments.
type SetVariableArguments struct {
	VariablesReference int    `json:"variablesReference"`
	Name               string `json:"name"`
	Value              string `json:"value"`
}

// SetVariableResponseBody is returned from setVariable.
type SetVariableResponseBody struct {
	Value              string `json:"value"`
	Type               string `json:"type,omitempty"`
	VariablesReference int    `json:"variablesReference"`
}

// SourceArguments captures DAP source arguments.
type SourceArguments struct {
	Source          *Source `json:"source,omitempty"`
	SourceReference int     `json:"sourceReference,omitempty"`
}

// SourceResponseBody is returned from source.
type SourceResponseBody struct {
	Content  string `json:"content"`
	MimeType string `json:"mimeType,omitempty"`
}

// LoadedSourcesResponseBody is returned from loadedSources.
type LoadedSourcesResponseBody struct {
	Sources []Source `json:"sources"`
}

// ContinueResponseBody is returned from continue.
type ContinueResponseBody struct {
	AllThreadsContinued bool `json:"allThreadsContinued"`
}

// ProcessEventBody describes a launched or attached process.
type ProcessEventBody struct {
	Name            string `json:"name"`
	SystemProcessID int    `json:"systemProcessId,omitempty"`
	IsLocalProcess  bool   `json:"isLocalProcess"`
	StartMethod     string `json:"startMethod,omitempty"`
}

// StoppedEventBody describes why execution stopped.
type StoppedEventBody struct {
	Reason            string `json:"reason"`
	Description       string `json:"description,omitempty"`
	ThreadID          int    `json:"threadId"`
	Text              string `json:"text,omitempty"`
	AllThreadsStopped bool   `json:"allThreadsStopped"`
	HitBreakpointIDs  []int  `json:"hitBreakpointIds,omitempty"`
}

// ContinuedEventBody describes resumed execution.
type ContinuedEventBody struct {
	ThreadID            int  `json:"threadId"`
	AllThreadsContinued bool `json:"allThreadsContinued"`
}

// BreakpointEventBody notifies the client about breakpoint state changes.
type BreakpointEventBody struct {
	Reason     string     `json:"reason"`
	Breakpoint Breakpoint `json:"breakpoint"`
}

// OutputEventBody forwards console/stdout/stderr output.
type OutputEventBody struct {
	Category string `json:"category,omitempty"`
	Output   string `json:"output"`
}

// ExitedEventBody reports the debuggee exit code.
type ExitedEventBody struct {
	ExitCode int `json:"exitCode"`
}
