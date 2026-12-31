package jsc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// LaunchConfig configures spawning a Bun process under the inspector.
type LaunchConfig struct {
	Runtime     string
	RuntimeArgs []string
	Program     string
	Args        []string
	Cwd         string
	Env         map[string]string
	StrictEnv   bool
	Mode        string
	StopOnEntry bool
}

// Process owns a launched Bun child process and its temporary inspector sockets.
type Process struct {
	Cmd        *exec.Cmd
	PID        int
	InspectURL string
	tempDir    string
	notifyLn   net.Listener
	exited     chan struct{}
	exitCode   int
	exitOnce   sync.Once
	stderrMu   sync.Mutex
	stderrTail []string
	onOutput   func(category, text string)
	onExit     func(code int)
	closeOnce  sync.Once
	outputWG   sync.WaitGroup
}

// IsTestFile reports whether path looks like a Bun test file.
func IsTestFile(path string) bool {
	lower := strings.ToLower(path)
	for _, suffix := range []string{
		".test.ts", ".test.tsx", ".test.js", ".test.jsx", ".test.mts", ".test.cts", ".test.mjs", ".test.cjs",
		".spec.ts", ".spec.tsx", ".spec.js", ".spec.jsx", ".spec.mts", ".spec.cts", ".spec.mjs", ".spec.cjs",
	} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// Launch spawns Bun with BUN_INSPECT and BUN_INSPECT_NOTIFY Unix sockets and
// waits until Bun signals that its inspector socket is ready (or exits early).
func Launch(ctx context.Context, cfg LaunchConfig, onOutput func(category, text string), onExit func(code int)) (*Process, error) {
	runtime := cfg.Runtime
	if runtime == "" {
		runtime = "bun"
	}

	var args []string
	args = append(args, cfg.RuntimeArgs...)
	if (cfg.Mode == "test" || (cfg.Mode == "" && cfg.Program != "" && IsTestFile(cfg.Program))) && !slices.Contains(args, "test") {
		args = append([]string{"test"}, args...)
	}
	if cfg.Program != "" {
		args = append(args, cfg.Program)
	}
	args = append(args, cfg.Args...)

	tmpDir, err := os.MkdirTemp("", "bun-dap-*")
	if err != nil {
		return nil, fmt.Errorf("jsc: create temp dir: %w", err)
	}
	notifySock := filepath.Join(tmpDir, "notify.sock")
	inspectSock := filepath.Join(tmpDir, "inspect.sock")

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", notifySock)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("jsc: listen notify socket: %w", err)
	}

	query := "wait=1"
	if cfg.StopOnEntry {
		query = "break=1"
	}
	inspectURL := fmt.Sprintf("ws+unix://%s?%s", inspectSock, query)

	env := buildEnv(cfg.Env, cfg.StrictEnv)
	env = setEnv(env, "BUN_INSPECT", inspectURL)
	env = setEnv(env, "BUN_INSPECT_NOTIFY", "unix://"+notifySock)
	env = setEnv(env, "BUN_QUIET_DEBUG_LOGS", "1")
	env = setEnv(env, "BUN_DEBUG_QUIET_LOGS", "1")

	// #nosec G204 -- runtime and args are intentionally provided by the DAP launch request.
	// Use context.Background() so process lifetime is owned by Close(), not the RPC timeout.
	cmd := exec.CommandContext(context.Background(), runtime, args...)
	cmd.Env = env
	if cfg.Cwd != "" {
		cmd.Dir = cfg.Cwd
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(tmpDir)
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(tmpDir)
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("jsc: start %s: %w", runtime, err)
	}

	p := &Process{
		Cmd:        cmd,
		PID:        cmd.Process.Pid,
		InspectURL: "ws+unix://" + inspectSock,
		tempDir:    tmpDir,
		notifyLn:   ln,
		exited:     make(chan struct{}),
		onOutput:   onOutput,
		onExit:     onExit,
	}

	p.outputWG.Add(2)
	go p.pumpStream(stdout, "stdout")
	go p.pumpStream(stderr, "stderr")
	go p.waitExit()

	if err := p.waitNotify(ctx); err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}

func (p *Process) waitNotify(ctx context.Context) error {
	readyCh := make(chan error, 1)
	go func() {
		conn, err := p.notifyLn.Accept()
		if err != nil {
			readyCh <- err
			return
		}
		_ = conn.Close()
		readyCh <- nil
	}()

	select {
	case err := <-readyCh:
		_ = p.notifyLn.Close()
		if err != nil {
			return fmt.Errorf("jsc: waiting for BUN_INSPECT_NOTIFY: %w", err)
		}
		return nil
	case <-p.exited:
		_ = p.notifyLn.Close()
		return fmt.Errorf("jsc: bun exited before inspector ready (code %d): %s", p.exitCode, p.stderrSummary())
	case <-ctx.Done():
		_ = p.notifyLn.Close()
		return fmt.Errorf("jsc: timed out waiting for bun inspector: %w", ctx.Err())
	}
}

func (p *Process) pumpStream(r io.Reader, category string) {
	defer p.outputWG.Done()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if category == "stderr" {
			p.stderrMu.Lock()
			if len(p.stderrTail) >= 20 {
				p.stderrTail = p.stderrTail[1:]
			}
			p.stderrTail = append(p.stderrTail, line)
			p.stderrMu.Unlock()
		}
		if p.onOutput != nil {
			p.onOutput(category, line+"\n")
		}
	}
}

func (p *Process) stderrSummary() string {
	p.stderrMu.Lock()
	defer p.stderrMu.Unlock()
	if len(p.stderrTail) == 0 {
		return "no stderr output"
	}
	return strings.Join(p.stderrTail, " | ")
}

func (p *Process) waitExit() {
	err := p.Cmd.Wait()
	code := 0
	if err != nil {
		if p.Cmd.ProcessState != nil {
			code = p.Cmd.ProcessState.ExitCode()
		} else {
			code = -1
		}
	}
	p.outputWG.Wait()
	p.exitOnce.Do(func() {
		p.exitCode = code
		close(p.exited)
	})
	if p.onExit != nil {
		p.onExit(code)
	}
}

// WaitExited returns a channel closed when the child process exits.
func (p *Process) WaitExited() <-chan struct{} {
	return p.exited
}

// Close terminates the child process group if still running and removes temp sockets.
func (p *Process) Close() error {
	p.closeOnce.Do(func() {
		if p.notifyLn != nil {
			_ = p.notifyLn.Close()
		}
		select {
		case <-p.exited:
		default:
			if p.Cmd.Process != nil {
				// Kill process group cleanly; fall back to direct process kill.
				if err := syscall.Kill(-p.Cmd.Process.Pid, syscall.SIGTERM); err != nil {
					_ = p.Cmd.Process.Signal(syscall.SIGTERM)
				}
				select {
				case <-p.exited:
				case <-time.After(1 * time.Second):
					_ = syscall.Kill(-p.Cmd.Process.Pid, syscall.SIGKILL)
					_ = p.Cmd.Process.Kill()
					select {
					case <-p.exited:
					case <-time.After(2 * time.Second):
					}
				}
			}
		}
		if p.tempDir != "" {
			_ = os.RemoveAll(p.tempDir)
		}
	})
	return nil
}

func buildEnv(overrides map[string]string, strict bool) []string {
	var env []string
	if !strict {
		env = append(env, os.Environ()...)
	}
	for k, v := range overrides {
		env = setEnv(env, k, v)
	}
	return env
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}
