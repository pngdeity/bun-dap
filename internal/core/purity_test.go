package core

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var forbiddenImports = map[string]string{
	"encoding/json": "JSON decoding belongs to the Imperative Shell",
	"context":       "cancellation belongs to the Imperative Shell",
	"net":           "network I/O belongs to the Imperative Shell",
	"net/http":      "network I/O belongs to the Imperative Shell",
	"net/url":       "URL parsing belongs to the Imperative Shell",
	"os":            "process and file I/O belongs to the Imperative Shell",
	"os/exec":       "process spawning belongs to the Imperative Shell",
	"os/signal":     "signal handling belongs to the Imperative Shell",
	"syscall":       "OS syscalls belong to the Imperative Shell",
	"io":            "stream I/O belongs to the Imperative Shell",
	"io/fs":         "filesystem I/O belongs to the Imperative Shell",
	"bufio":         "stream I/O belongs to the Imperative Shell",
	"sync":          "concurrency belongs to the Imperative Shell",
	"sync/atomic":   "concurrency belongs to the Imperative Shell",
	"time":          "clocks and timeouts belong to the Imperative Shell",
	"crypto/rand":   "entropy belongs to the Imperative Shell",
	"math/rand":     "entropy belongs to the Imperative Shell",
	"log":           "logging belongs to the Imperative Shell",
	"log/slog":      "logging belongs to the Imperative Shell",
	"slog":          "logging belongs to the Imperative Shell",
	"reflect":       "reflection belongs outside the pure core",
	"unsafe":        "unsafe punning belongs outside the pure core",
	"path/filepath": "OS path resolution belongs to the Imperative Shell",
	"runtime":       "runtime inspection belongs to the Imperative Shell",
}

// TestFunctionalCoreImportsNoIO recursively enforces the purity boundary across
// internal/core/... and internal/protocol/....
func TestFunctionalCoreImportsNoIO(t *testing.T) {
	roots := []string{".", filepath.Join("..", "protocol")}
	fset := token.NewFileSet()
	var checked int

	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			checked++
			for _, imp := range f.Imports {
				p, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatalf("unquote import in %s: %v", path, err)
				}
				if reason, bad := forbiddenImports[p]; bad {
					t.Errorf("%s imports %q: %s", path, p, reason)
				}
				if strings.Contains(p, "/internal/shell") {
					t.Errorf("%s imports shell package %q", path, p)
				}
				if p == "github.com/coder/websocket" {
					t.Errorf("%s imports websocket client %q", path, p)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}

	if checked == 0 {
		t.Fatal("no non-test Go files found; purity check would pass vacuously")
	}
	t.Logf("checked %d source files across internal/core and internal/protocol for purity", checked)
}
