// Package wasmtest builds the Go extension module used by tests.
package wasmtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/tetratelabs/wazero"
)

type build struct {
	once sync.Once
	path string
	err  error
}

var (
	builds = map[string]*build{"": {}, "fetch": {}}
	cache  = wazero.NewCompilationCache()
)

// Cache is a compilation cache shared by tests to avoid recompiling modules.
func Cache() wazero.CompilationCache { return cache }

// Guest returns the path of the test module without the fetch capability.
func Guest(t testing.TB) string { return guest(t, "") }

// Fetcher returns the path of the test module that imports fetch.
func Fetcher(t testing.TB) string { return guest(t, "fetch") }

func guest(t testing.TB, tags string) string {
	t.Helper()
	b := builds[tags]
	b.once.Do(func() {
		_, file, _, _ := runtime.Caller(0)
		src := filepath.Join(filepath.Dir(file), "testdata", "guest")
		dir, err := os.MkdirTemp("", "parallax7-guest-")
		if err != nil {
			b.err = err
			return
		}
		b.path = filepath.Join(dir, "guest.wasm")
		args := []string{"build", "-buildmode=c-shared", "-o", b.path}
		if tags != "" {
			args = append(args, "-tags", tags)
		}
		cmd := exec.Command("go", append(args, ".")...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0", "GOFLAGS=")
		if out, err := cmd.CombinedOutput(); err != nil {
			b.err = &buildError{out: string(out), err: err}
		}
	})
	if b.err != nil {
		t.Fatalf("build test module: %v", b.err)
	}
	return b.path
}

type buildError struct {
	out string
	err error
}

func (e *buildError) Error() string { return e.err.Error() + ": " + e.out }

// Read returns the bytes of a module built by Guest or Fetcher.
func Read(t testing.TB, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
