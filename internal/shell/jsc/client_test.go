package jsc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestDialSendsRefEventLoopHeaderAndRoundTrips(t *testing.T) {
	headerCh := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headerCh <- r.Header.Get("Ref-Event-Loop")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

		ctx := r.Context()
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var req outgoingRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"method":"Debugger.scriptParsed","params":{"scriptId":"1","url":"/a.ts"}}`))
		resp, _ := json.Marshal(map[string]any{
			"id":     req.ID,
			"result": map[string]any{"ok": true},
		})
		_ = conn.Write(ctx, websocket.MessageText, resp)
		time.Sleep(50 * time.Millisecond)
	}))
	defer srv.Close()

	evCh := make(chan string, 1)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	client, err := Dial(ctx, wsURL, func(method string, _ json.RawMessage) {
		evCh <- method
	}, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = client.Close() }()

	if got := <-headerCh; got != "0" {
		t.Fatalf("Ref-Event-Loop header = %q, want %q", got, "0")
	}

	var out struct {
		OK bool `json:"ok"`
	}
	if err := client.Call(ctx, "Inspector.enable", nil, &out); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !out.OK {
		t.Fatalf("expected ok=true, got %+v", out)
	}
	if ev := <-evCh; ev != "Debugger.scriptParsed" {
		t.Fatalf("event = %q, want Debugger.scriptParsed", ev)
	}
}

func TestCallReturnsErrClosedWhenPeerClosesAfterRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, _, _ = conn.Read(r.Context())
		_ = conn.Close(websocket.StatusNormalClosure, "bye")
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	client, err := Dial(ctx, wsURL, nil, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = client.Close() }()

	err = client.Call(ctx, "Debugger.resume", nil, nil)
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed, got %v", err)
	}
	if !client.IsClosed() {
		t.Fatal("expected client.IsClosed() to be true")
	}
}

func TestIsTestFile(t *testing.T) {
	if !IsTestFile("foo.test.ts") || !IsTestFile("/a/b/bar.spec.js") {
		t.Fatal("expected test files to be detected")
	}
	if IsTestFile("foo.ts") || IsTestFile("testing.ts") {
		t.Fatal("unexpected test file match")
	}
}
