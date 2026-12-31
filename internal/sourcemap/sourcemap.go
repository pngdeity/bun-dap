// Package sourcemap implements a pure-Go Source Map v3 VLQ decoder tailored
// for Bun's inline data-URI source maps.
package sourcemap

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

var sourceMappingURLRe = regexp.MustCompile(`//[#@]\s*sourceMappingURL=([^\s]+)`)

const vlqChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

var vlqTable [128]int8

func init() {
	for i := range vlqTable {
		vlqTable[i] = -1
	}
	for i := 0; i < len(vlqChars); i++ {
		vlqTable[vlqChars[i]] = int8(i)
	}
}

// Mapping is a single decoded Source Map v3 entry (all coordinates 0-based).
type Mapping struct {
	GenLine  int
	GenCol   int
	SrcIdx   int
	OrigLine int
	OrigCol  int
}

// Map holds decoded Source Map v3 forward and reverse lookup indices.
type Map struct {
	Sources   []string
	byGen     map[int][]Mapping
	byOrig    map[int][]Mapping
	origLines []int
}

type rawSourceMap struct {
	Version  int      `json:"version"`
	Sources  []string `json:"sources"`
	Mappings string   `json:"mappings"`
}

// ParseSourceMapURL parses a Bun Debugger.scriptParsed sourceMapURL value.
// It accepts inline `data:...` URIs (base64, base64url, or percent-encoded)
// as well as `//# sourceMappingURL=...` comment strings.
func ParseSourceMapURL(raw string) (*Map, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("sourcemap: empty sourceMapURL")
	}
	if !strings.HasPrefix(raw, "data:") {
		m := sourceMappingURLRe.FindStringSubmatch(raw)
		if len(m) < 2 {
			return nil, fmt.Errorf("sourcemap: unsupported sourceMapURL %q", truncate(raw, 80))
		}
		raw = m[1]
	}
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return nil, errors.New("sourcemap: malformed data URI (missing comma)")
	}
	meta := strings.ToLower(raw[:comma])
	payload := raw[comma+1:]

	var decoded []byte
	var err error
	if strings.Contains(meta, ";base64") {
		decoded, err = decodeBase64Flexible(payload)
		if err != nil {
			return nil, fmt.Errorf("sourcemap: decode base64: %w", err)
		}
	} else {
		unescaped, uerr := url.QueryUnescape(payload)
		if uerr != nil {
			return nil, fmt.Errorf("sourcemap: decode data URI: %w", uerr)
		}
		decoded = []byte(unescaped)
	}
	return ParseJSON(decoded)
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	// Try percent-decoding only when '%' is present.
	if strings.ContainsRune(s, '%') {
		if u, err := url.QueryUnescape(s); err == nil {
			s = u
		}
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	var lastErr error
	for _, enc := range encodings {
		b, err := enc.DecodeString(s)
		if err == nil {
			return b, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// ParseJSON parses a raw Source Map v3 JSON payload.
func ParseJSON(data []byte) (*Map, error) {
	var raw rawSourceMap
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("sourcemap: unmarshal JSON: %w", err)
	}
	if raw.Version != 3 {
		return nil, fmt.Errorf("sourcemap: unsupported version %d (want 3)", raw.Version)
	}
	sm := &Map{
		Sources: raw.Sources,
		byGen:   make(map[int][]Mapping),
		byOrig:  make(map[int][]Mapping),
	}
	if err := sm.decodeMappings(raw.Mappings); err != nil {
		return nil, err
	}
	for line, list := range sm.byGen {
		sort.Slice(list, func(i, j int) bool { return list[i].GenCol < list[j].GenCol })
		sm.byGen[line] = list
	}
	sm.origLines = make([]int, 0, len(sm.byOrig))
	for line, list := range sm.byOrig {
		sort.Slice(list, func(i, j int) bool { return list[i].OrigCol < list[j].OrigCol })
		sm.byOrig[line] = list
		sm.origLines = append(sm.origLines, line)
	}
	sort.Ints(sm.origLines)
	return sm, nil
}

func (m *Map) decodeMappings(mappings string) error {
	if mappings == "" {
		return nil
	}
	var (
		srcIdx   int
		origLine int
		origCol  int
	)
	lines := strings.Split(mappings, ";")
	for genLine, lineStr := range lines {
		if lineStr == "" {
			continue
		}
		genCol := 0
		segments := strings.Split(lineStr, ",")
		for _, seg := range segments {
			if seg == "" {
				continue
			}
			fields, err := decodeVLQSegment(seg)
			if err != nil {
				return fmt.Errorf("sourcemap: line %d segment %q: %w", genLine, seg, err)
			}
			if len(fields) == 0 {
				continue
			}
			genCol += fields[0]
			if len(fields) < 4 {
				// 1-field generated-only mapping carries no source position.
				continue
			}
			srcIdx += fields[1]
			origLine += fields[2]
			origCol += fields[3]

			entry := Mapping{
				GenLine:  genLine,
				GenCol:   genCol,
				SrcIdx:   srcIdx,
				OrigLine: origLine,
				OrigCol:  origCol,
			}
			m.byGen[genLine] = append(m.byGen[genLine], entry)
			m.byOrig[origLine] = append(m.byOrig[origLine], entry)
		}
	}
	return nil
}

func decodeVLQSegment(seg string) ([]int, error) {
	out := make([]int, 0, 5)
	pos := 0
	for pos < len(seg) {
		val, next, err := decodeVLQValue(seg, pos)
		if err != nil {
			return nil, err
		}
		out = append(out, val)
		pos = next
	}
	return out, nil
}

func decodeVLQValue(s string, pos int) (int, int, error) {
	var result int
	var shift uint
	for {
		if pos >= len(s) {
			return 0, pos, errors.New("unexpected end of VLQ sequence")
		}
		ch := s[pos]
		pos++
		if ch >= 128 || vlqTable[ch] < 0 {
			return 0, pos, fmt.Errorf("invalid base64 VLQ character %q", ch)
		}
		digit := int(vlqTable[ch])
		continuation := (digit & 32) != 0
		digit &= 31
		if shift >= 32 {
			return 0, pos, errors.New("VLQ integer overflow")
		}
		result += digit << shift
		shift += 5
		if !continuation {
			break
		}
	}
	isNeg := (result & 1) != 0
	mag := result >> 1
	if isNeg {
		return -mag, pos, nil
	}
	return mag, pos, nil
}

// Original maps a 0-based generated position to its 0-based original source
// location using greatest-lower-bound column matching on genLine.
func (m *Map) Original(genLine, genCol int) (string, int, int, bool) {
	if m == nil {
		return "", 0, 0, false
	}
	list := m.byGen[genLine]
	if len(list) == 0 {
		return "", 0, 0, false
	}
	idx := sort.Search(len(list), func(i int) bool { return list[i].GenCol > genCol })
	if idx > 0 {
		idx--
	}
	entry := list[idx]
	file := ""
	if entry.SrcIdx >= 0 && entry.SrcIdx < len(m.Sources) {
		file = m.Sources[entry.SrcIdx]
	}
	return file, entry.OrigLine, entry.OrigCol, true
}

// Generated maps a 0-based original source position to a 0-based generated
// position. If origLine has no exact mapping, it snaps forward to the nearest
// subsequent mapped line in the script.
func (m *Map) Generated(origLine, origCol int) (int, int, bool) {
	if m == nil {
		return 0, 0, false
	}
	if entry, ok := findOrigEntry(m.byOrig[origLine], origCol); ok {
		return entry.GenLine, entry.GenCol, true
	}
	idx := sort.SearchInts(m.origLines, origLine)
	if idx < len(m.origLines) {
		if entry, ok := findOrigEntry(m.byOrig[m.origLines[idx]], 0); ok {
			return entry.GenLine, entry.GenCol, true
		}
	}
	return 0, 0, false
}

func findOrigEntry(list []Mapping, origCol int) (Mapping, bool) {
	if len(list) == 0 {
		return Mapping{}, false
	}
	idx := sort.Search(len(list), func(i int) bool { return list[i].OrigCol >= origCol })
	if idx < len(list) {
		return list[idx], true
	}
	return list[0], true
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
