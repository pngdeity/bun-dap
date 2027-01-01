package core

import (
	"testing"

	"github.com/pngdeity/bun-dap/internal/protocol"
)

func TestFormatRemoteObjectNumbers(t *testing.T) {
	tests := []struct {
		name string
		obj  protocol.JSRemoteObject
		want string
	}{
		{
			name: "large positive safe integer without description",
			obj:  protocol.JSRemoteObject{Type: "number", Value: float64(2100301872)},
			want: "2100301872",
		},
		{
			name: "large negative safe integer without description",
			obj:  protocol.JSRemoteObject{Type: "number", Value: float64(-3674868451)},
			want: "-3674868451",
		},
		{
			name: "number with explicit description",
			obj:  protocol.JSRemoteObject{Type: "number", Value: float64(2100301872), Description: "2100301872"},
			want: "2100301872",
		},
		{
			name: "fractional float",
			obj:  protocol.JSRemoteObject{Type: "number", Value: float64(3.14)},
			want: "3.14",
		},
		{
			name: "negative zero preserves description",
			obj:  protocol.JSRemoteObject{Type: "number", Value: float64(0), Description: "-0"},
			want: "-0",
		},
		{
			name: "NaN via description",
			obj:  protocol.JSRemoteObject{Type: "number", Description: "NaN"},
			want: "NaN",
		},
		{
			name: "boolean true",
			obj:  protocol.JSRemoteObject{Type: "boolean", Value: true},
			want: "true",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatRemoteObject(tc.obj); got != tc.want {
				t.Fatalf("FormatRemoteObject(%+v) = %q, want %q", tc.obj, got, tc.want)
			}
		})
	}
}
