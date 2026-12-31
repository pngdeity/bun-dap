package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/pngdeity/bun-dap/internal/shell/dapwire"
)

func TestEnqueueEventNeverBlocksReadPumpUnderBurst(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sess := New(serverConn)
	done := make(chan error, 1)
	go func() {
		done <- sess.Serve(ctx)
	}()

	// Do NOT read from clientConn yet so eventLoop blocks writing the first
	// console output frame across the synchronous net.Pipe.
	enqueueDone := make(chan struct{})
	go func() {
		defer close(enqueueDone)
		for i := 0; i < 1000; i++ {
			raw, _ := json.Marshal(map[string]any{
				"message": map[string]any{
					"level": "log",
					"text":  fmt.Sprintf("burst-%d", i),
				},
			})
			sess.enqueueEvent("Console.messageAdded", raw)
		}
		pausedRaw, _ := json.Marshal(map[string]any{
			"reason":     "pause",
			"callFrames": []map[string]any{},
		})
		sess.enqueueEvent("Debugger.paused", pausedRaw)
	}()

	select {
	case <-enqueueDone:
	case <-time.After(time.Second):
		t.Fatal("enqueueEvent blocked under console burst while DAP client reader was stalled")
	}

	// Now drain DAP frames from clientConn and assert the Debugger.paused event
	// was preserved despite the console backlog exceeding maxQueuedConsoleEvents.
	dc := dapwire.NewConn(clientConn)
	foundStopped := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			raw, err := dc.ReadRaw()
			if err != nil {
				return
			}
			var ev struct {
				Type  string `json:"type"`
				Event string `json:"event"`
			}
			if json.Unmarshal(raw, &ev) == nil && ev.Type == "event" && ev.Event == "stopped" {
				close(foundStopped)
				return
			}
		}
	}()

	select {
	case <-foundStopped:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stopped event after console burst")
	}

	cancel()
	_ = clientConn.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Session.Serve did not exit cleanly after cancel")
	}
	<-readerDone
}
