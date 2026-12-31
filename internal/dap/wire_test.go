package dap

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestWriteReadMessage(t *testing.T) {
	var buf bytes.Buffer
	want := []byte(`{"seq":1,"type":"request","command":"threads"}`)
	if err := WriteMessage(&buf, want); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}
	got, err := ReadMessage(bufio.NewReader(&buf))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestReadMessageErrors(t *testing.T) {
	if _, err := ReadMessage(bufio.NewReader(strings.NewReader("\r\n"))); err == nil {
		t.Fatal("expected missing Content-Length error")
	}
	if _, err := ReadMessage(bufio.NewReader(strings.NewReader("Content-Length: 999999999\r\n\r\n"))); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("expected ErrMessageTooLarge, got %v", err)
	}
	if _, err := ReadMessage(bufio.NewReader(strings.NewReader("Content-Length: -1\r\n\r\n"))); err == nil {
		t.Fatal("expected invalid Content-Length error")
	}
}

func TestConnRoundTrip(t *testing.T) {
	type rw struct {
		bytes.Buffer
	}
	var b bytes.Buffer
	c := NewConn(nopRWC{&b})
	if err := c.SendEvent("initialized", nil); err != nil {
		t.Fatal(err)
	}
	raw, err := c.ReadRaw()
	if err != nil {
		t.Fatal(err)
	}
	var ev Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Event != "initialized" || ev.Type != "event" || ev.Seq != 1 {
		t.Fatalf("unexpected event: %+v", ev)
	}
	_ = rw{}
}

type nopRWC struct{ *bytes.Buffer }

func (nopRWC) Close() error { return nil }
