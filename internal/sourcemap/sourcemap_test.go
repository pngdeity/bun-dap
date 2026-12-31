package sourcemap

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func encodeVLQ(val int) string {
	v := val << 1
	if val < 0 {
		v = ((-val) << 1) | 1
	}
	var b []byte
	for {
		digit := v & 31
		v >>= 5
		if v > 0 {
			digit |= 32
		}
		b = append(b, vlqChars[digit])
		if v == 0 {
			break
		}
	}
	return string(b)
}

func encodeSeg(fields ...int) string {
	var out string
	for _, f := range fields {
		out += encodeVLQ(f)
	}
	return out
}

func TestParseAndRoundTripMappings(t *testing.T) {
	// Simulate TypeScript where lines 0..3 are interfaces (stripped) and
	// orig line 4 maps to gen line 0, orig line 5 col 2 maps to gen line 1 col 2,
	// orig line 8 maps to gen line 2 (with a negative column delta).
	mappings := encodeSeg(0, 0, 4, 0) + ";" +
		encodeSeg(2, 0, 1, 2) + "," + encodeSeg(10, 0, 0, 12) + ";" +
		encodeSeg(0, 0, 3, -14)

	raw, err := json.Marshal(map[string]any{
		"version":  3,
		"sources":  []string{"example.ts"},
		"mappings": mappings,
	})
	if err != nil {
		t.Fatal(err)
	}

	sm, err := ParseJSON(raw)
	if err != nil {
		t.Fatalf("ParseJSON: %v", err)
	}

	// Original lookup with exact and greater column (GLB match).
	file, oLine, oCol, ok := sm.Original(1, 5)
	if !ok || file != "example.ts" || oLine != 5 || oCol != 2 {
		t.Fatalf("Original(1, 5) = (%q, %d, %d, %v), want (example.ts, 5, 2, true)", file, oLine, oCol, ok)
	}
	file, oLine, oCol, ok = sm.Original(1, 15)
	if !ok || file != "example.ts" || oLine != 5 || oCol != 14 {
		t.Fatalf("Original(1, 15) = (%q, %d, %d, %v), want (example.ts, 5, 14, true)", file, oLine, oCol, ok)
	}
	file, oLine, oCol, ok = sm.Original(2, 0)
	if !ok || file != "example.ts" || oLine != 8 || oCol != 0 {
		t.Fatalf("Original(2, 0) = (%q, %d, %d, %v), want (example.ts, 8, 0, true)", file, oLine, oCol, ok)
	}

	// Generated lookup on exact line.
	gLine, gCol, ok := sm.Generated(5, 0)
	if !ok || gLine != 1 || gCol != 2 {
		t.Fatalf("Generated(5, 0) = (%d, %d, %v), want (1, 2, true)", gLine, gCol, ok)
	}
	// Generated lookup on stripped interface line snaps forward to orig line 4 -> gen line 0.
	gLine, gCol, ok = sm.Generated(2, 0)
	if !ok || gLine != 0 || gCol != 0 {
		t.Fatalf("Generated(2, 0) = (%d, %d, %v), want (0, 0, true)", gLine, gCol, ok)
	}
}

func TestParseSourceMapURLVariants(t *testing.T) {
	payload := `{"version":3,"sources":["a.ts"],"mappings":"AAAA"}`

	cases := []struct {
		name string
		raw  string
	}{
		{"std-base64", "data:application/json;base64," + base64.StdEncoding.EncodeToString([]byte(payload))},
		{"raw-url-base64", "data:application/json;charset=utf-8;base64," + base64.RawURLEncoding.EncodeToString([]byte(payload))},
		{"comment-prefix", "//# sourceMappingURL=data:application/json;base64," + base64.StdEncoding.EncodeToString([]byte(payload))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sm, err := ParseSourceMapURL(tc.raw)
			if err != nil {
				t.Fatalf("ParseSourceMapURL(%s): %v", tc.name, err)
			}
			file, line, col, ok := sm.Original(0, 0)
			if !ok || file != "a.ts" || line != 0 || col != 0 {
				t.Fatalf("unexpected mapping: (%q, %d, %d, %v)", file, line, col, ok)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	if _, err := ParseSourceMapURL(""); err == nil {
		t.Fatal("expected error for empty URL")
	}
	if _, err := ParseSourceMapURL("https://example.com/a.js.map"); err == nil {
		t.Fatal("expected error for non-data URL")
	}
	if _, err := ParseJSON([]byte(`{"version":2,"sources":[],"mappings":""}`)); err == nil {
		t.Fatal("expected error for version != 3")
	}
	if _, err := ParseJSON([]byte(`{"version":3,"sources":["a.ts"],"mappings":"!!!"}`)); err == nil {
		t.Fatal("expected error for invalid VLQ")
	}
}
