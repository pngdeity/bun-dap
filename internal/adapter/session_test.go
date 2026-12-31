package adapter

import "testing"

func TestParseHitCondition(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"1", 0},
		{"5", 4},
		{">= 8", 7},
		{"== 3", 2},
	}
	for _, tc := range cases {
		if got := parseHitCondition(tc.in); got != tc.want {
			t.Fatalf("parseHitCondition(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestBuildLogExpression(t *testing.T) {
	got := buildLogExpression("iter={i} total={a + b} `raw` $1")
	want := "console.log(`iter=${i} total=${a + b} \\`raw\\` \\$1`)"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFormatRemoteObject(t *testing.T) {
	if got := formatRemoteObject(jscRemoteObject{Type: "undefined"}); got != "undefined" {
		t.Fatalf("got %q", got)
	}
	if got := formatRemoteObject(jscRemoteObject{Type: "object", Subtype: "null"}); got != "null" {
		t.Fatalf("got %q", got)
	}
	if got := formatRemoteObject(jscRemoteObject{Type: "string", Value: "hi"}); got != `"hi"` {
		t.Fatalf("got %q", got)
	}
	if got := formatRemoteObject(jscRemoteObject{Type: "number", Value: float64(42)}); got != "42" {
		t.Fatalf("got %q", got)
	}
}
