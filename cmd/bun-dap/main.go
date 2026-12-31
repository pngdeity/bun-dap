// Command bun-dap is a standalone Debug Adapter Protocol (DAP) server for Bun.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/pngdeity/bun-dap/internal/shell/adapter"
	"github.com/pngdeity/bun-dap/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "bun-dap: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bun-dap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "print version information and exit")
	listenAddr := fs.String("listen", "", "listen on TCP address (e.g. 127.0.0.1:0) instead of stdio")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		_, err := fmt.Fprintf(stdout, "bun-dap %s\n", version.Info())
		return err
	}

	if *listenAddr != "" {
		return serveTCP(ctx, *listenAddr, stderr)
	}
	sess := adapter.New(&stdioRWC{r: stdin, w: stdout})
	return sess.Serve(ctx)
}

func serveTCP(ctx context.Context, addr string, stderr io.Writer) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	defer func() { _ = ln.Close() }()
	_, _ = fmt.Fprintf(stderr, "bun-dap listening on %s\n", ln.Addr().String())

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	conn, err := ln.Accept()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("accept: %w", err)
	}
	sess := adapter.New(conn)
	return sess.Serve(ctx)
}

type stdioRWC struct {
	r io.Reader
	w io.Writer
}

func (s *stdioRWC) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *stdioRWC) Write(p []byte) (int, error) { return s.w.Write(p) }
func (*stdioRWC) Close() error                  { return nil }
