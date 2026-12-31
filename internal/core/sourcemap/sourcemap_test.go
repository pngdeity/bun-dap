package sourcemap

import "testing"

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

func TestNewAndRoundTripMappings(t *testing.T) {
	mappings := encodeSeg(0, 0, 4, 0) + ";" +
		encodeSeg(2, 0, 1, 2) + "," + encodeSeg(10, 0, 0, 12) + ";" +
		encodeSeg(0, 0, 3, -14)

	sm, err := New([]string{"example.ts"}, mappings)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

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

	gLine, gCol, ok := sm.Generated(5, 0)
	if !ok || gLine != 1 || gCol != 2 {
		t.Fatalf("Generated(5, 0) = (%d, %d, %v), want (1, 2, true)", gLine, gCol, ok)
	}
	// Stripped interface line snaps forward to orig line 4 -> gen line 0.
	gLine, gCol, ok = sm.Generated(2, 0)
	if !ok || gLine != 0 || gCol != 0 {
		t.Fatalf("Generated(2, 0) = (%d, %d, %v), want (0, 0, true)", gLine, gCol, ok)
	}
}

func TestNewErrorsAndNilReceiver(t *testing.T) {
	if _, err := New([]string{"a.ts"}, "!!!"); err == nil {
		t.Fatal("expected error for invalid VLQ")
	}
	if _, err := New([]string{"a.ts"}, "g"); err == nil {
		t.Fatal("expected error for truncated VLQ")
	}
	var nilMap *Map
	if _, _, _, ok := nilMap.Original(0, 0); ok {
		t.Fatal("expected false from nil Original")
	}
	if _, _, ok := nilMap.Generated(0, 0); ok {
		t.Fatal("expected false from nil Generated")
	}
}
