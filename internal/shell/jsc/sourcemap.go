package jsc

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/pngdeity/bun-dap/internal/core/sourcemap"
)

var sourceMappingURLRe = regexp.MustCompile(`//[#@]\s*sourceMappingURL=([^\s]+)`)

type rawSourceMap struct {
	Version  int      `json:"version"`
	Sources  []string `json:"sources"`
	Mappings string   `json:"mappings"`
}

// ParseSourceMapURL parses a Bun Debugger.scriptParsed sourceMapURL value.
// It accepts inline `data:` URIs (base64, base64url, or percent-encoded)
// as well as `//# sourceMappingURL=...` comment strings.
func ParseSourceMapURL(raw string) (*sourcemap.Map, error) {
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
	return ParseSourceMapJSON(decoded)
}

// ParseSourceMapJSON decodes a raw Source Map v3 JSON payload and builds a
// pure sourcemap.Map index.
func ParseSourceMapJSON(data []byte) (*sourcemap.Map, error) {
	var raw rawSourceMap
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("sourcemap: unmarshal JSON: %w", err)
	}
	if raw.Version != 3 {
		return nil, fmt.Errorf("sourcemap: unsupported version %d (want 3)", raw.Version)
	}
	return sourcemap.New(raw.Sources, raw.Mappings)
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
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

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
