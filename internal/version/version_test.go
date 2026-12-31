package version

import (
	"strings"
	"testing"
)

func TestInfo(t *testing.T) {
	origV, origC, origD := Version, Commit, Date
	t.Cleanup(func() {
		Version, Commit, Date = origV, origC, origD
	})

	Version, Commit, Date = "0.1.0", "", ""
	if got := Info(); got != "0.1.0" {
		t.Fatalf("got %q, want %q", got, "0.1.0")
	}

	Version, Commit, Date = "0.1.0", "abc1234", ""
	if got := Info(); got != "0.1.0 (abc1234)" {
		t.Fatalf("got %q, want %q", got, "0.1.0 (abc1234)")
	}

	Version, Commit, Date = "0.1.0", "abc1234", "2026-12-31T00:00:00Z"
	if got := Info(); !strings.Contains(got, "0.1.0") || !strings.Contains(got, "abc1234") || !strings.Contains(got, "2026-12-31T00:00:00Z") {
		t.Fatalf("unexpected Info() output: %q", got)
	}
}
