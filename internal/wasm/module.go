// Package wasm runs extension modules compiled to WebAssembly.
//
// A module follows the contract in docs/extensions.md: it exports memory,
// alloc, contract_version and one function per hook, and may import the host
// functions of the "parallax" module that the configuration grants.
package wasm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"github.com/myrk-kale/parallax7/internal/extension"
)

const (
	pageSize           = 64 << 10
	defaultMemoryPages = 2048 // 128 MiB
	instantiateTimeout = 30 * time.Second
)

// Options configure a module.
type Options struct {
	// ID names the module in logs.
	ID string
	// MemoryBytes caps the linear memory of each instance.
	MemoryBytes int64
	// Instances caps the instances running calls at the same time.
	Instances int
	// Config is the private configuration returned by config_read.
	Config []byte
	// FetchHosts enables fetch for these host or host:port values.
	FetchHosts []string
	// MaxOutput caps the result size of one call.
	MaxOutput int
	// Cache shares compiled code between runtimes.
	Cache wazero.CompilationCache
	// Logf receives module log lines.
	Logf func(string, ...any)
	// WasmDebug routes guest WASI stderr through a bounded writer.
	WasmDebug bool
}

// Module is a compiled extension with a pool of instances.
type Module struct {
	id        string
	runtime   wazero.Runtime
	compiled  wazero.CompiledModule
	config    wazero.ModuleConfig
	exports   map[string]bool
	idle      chan api.Module
	slots     chan struct{}
	maxOutput int
	metricsMu sync.Mutex
	metrics   ModuleMetrics
	closeOnce sync.Once
}

// ModuleMetrics is a point-in-time snapshot of guest execution counters.
type ModuleMetrics struct {
	ID                                                        string
	Calls, Errors, Saturated, Aborts, InputBytes, OutputBytes uint64
	InFlight, Capacity                                        int
	TotalDuration                                             time.Duration
	MaxDuration                                               time.Duration
}

// Metrics returns aggregate execution metrics; it contains no request data.
func (m *Module) Metrics() ModuleMetrics {
	m.metricsMu.Lock()
	defer m.metricsMu.Unlock()
	snapshot := m.metrics
	snapshot.ID, snapshot.InFlight, snapshot.Capacity = m.id, len(m.slots), cap(m.slots)
	return snapshot
}

var _ extension.Runner = (*Module)(nil)

// Load compiles a module, links the granted host functions and checks the
// contract by instantiating it once.
func Load(ctx context.Context, code []byte, opts Options) (*Module, error) {
	if opts.Instances <= 0 {
		opts.Instances = 4
	}
	pages := uint32(defaultMemoryPages)
	if opts.MemoryBytes > 0 {
		pages = uint32((opts.MemoryBytes + pageSize - 1) / pageSize)
	}
	if opts.MaxOutput <= 0 {
		opts.MaxOutput = 64 << 20
	}
	cfg := wazero.NewRuntimeConfig().WithCloseOnContextDone(true).WithMemoryLimitPages(pages)
	if opts.Cache != nil {
		cfg = cfg.WithCompilationCache(opts.Cache)
	}
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	m, err := load(ctx, rt, code, opts)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, err
	}
	return m, nil
}

func load(ctx context.Context, rt wazero.Runtime, code []byte, opts Options) (*Module, error) {
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return nil, fmt.Errorf("wasi: %w", err)
	}
	h := newHost(opts)
	if err := h.instantiate(ctx, rt); err != nil {
		return nil, fmt.Errorf("host functions: %w", err)
	}
	compiled, err := rt.CompileModule(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("compile: %w", err)
	}
	exports := map[string]bool{}
	for name, def := range compiled.ExportedFunctions() {
		exports[name] = true
		if name == "alloc" && !signature(def, []api.ValueType{api.ValueTypeI32}, []api.ValueType{api.ValueTypeI32}) {
			return nil, errors.New("export alloc must be (i32) -> i32")
		}
		if name == "contract_version" && !signature(def, nil, []api.ValueType{api.ValueTypeI32}) {
			return nil, errors.New("export contract_version must be () -> i32")
		}
	}
	if _, ok := compiled.ExportedMemories()["memory"]; !ok {
		return nil, errors.New("module must export memory")
	}
	for _, name := range []string{"alloc", "contract_version"} {
		if !exports[name] {
			return nil, fmt.Errorf("module must export %s", name)
		}
	}
	for _, imp := range compiled.ImportedFunctions() {
		module, name, _ := imp.Import()
		if module == hostModule && !h.provides(name) {
			return nil, fmt.Errorf("module imports %s.%s, which is not granted", module, name)
		}
	}
	m := &Module{
		id:       opts.ID,
		runtime:  rt,
		compiled: compiled,
		config: wazero.NewModuleConfig().
			WithName("").
			WithStartFunctions("_initialize").
			WithSysWalltime().
			WithSysNanotime().
			WithRandSource(rand.Reader),
		exports:   exports,
		idle:      make(chan api.Module, opts.Instances),
		slots:     make(chan struct{}, opts.Instances),
		maxOutput: opts.MaxOutput,
	}
	if opts.WasmDebug {
		m.config = m.config.WithStderr(&boundedStderr{dst: os.Stderr})
	}
	inst, err := m.instantiate()
	if err != nil {
		return nil, err
	}
	r, err := inst.ExportedFunction("contract_version").Call(ctx)
	if err != nil {
		_ = inst.Close(ctx)
		return nil, fmt.Errorf("contract_version: %w", err)
	}
	if v := int32(r[0]); v != extension.ContractVersion {
		_ = inst.Close(ctx)
		return nil, fmt.Errorf("contract version %d is not supported, want %d", v, extension.ContractVersion)
	}
	m.idle <- inst
	return m, nil
}

// HookSignature is the type of every hook export: (ptr, len) -> packed result.
func signature(def api.FunctionDefinition, params, results []api.ValueType) bool {
	return bytes.Equal(def.ParamTypes(), params) && bytes.Equal(def.ResultTypes(), results)
}

// Exports reports whether the module exports a function.
func (m *Module) Exports(name string) bool { return m.exports[name] }

// CheckHook verifies that the module implements a hook with the contract type.
func (m *Module) CheckHook(h extension.Hook) error {
	def, ok := m.compiled.ExportedFunctions()[h.Export()]
	if !ok {
		return fmt.Errorf("module does not export %s for hook %s", h.Export(), h)
	}
	if !signature(def, []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{api.ValueTypeI64}) {
		return fmt.Errorf("export %s must be (i32, i32) -> i64", h.Export())
	}
	return nil
}

func (m *Module) instantiate() (api.Module, error) {
	ctx, cancel := context.WithTimeout(context.Background(), instantiateTimeout)
	defer cancel()
	inst, err := m.runtime.InstantiateModule(ctx, m.compiled, m.config)
	if err != nil {
		return nil, fmt.Errorf("instantiate: %w", err)
	}
	return inst, nil
}

func (m *Module) acquire(ctx context.Context) (api.Module, error) {
	select {
	case m.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, extension.ErrSaturated
	}
	select {
	case inst := <-m.idle:
		return inst, nil
	default:
	}
	inst, err := m.instantiate()
	if err != nil {
		<-m.slots
		return nil, err
	}
	return inst, nil
}

func (m *Module) release(inst api.Module, healthy bool) {
	if healthy && !inst.IsClosed() {
		m.idle <- inst
	} else {
		_ = inst.Close(context.Background())
	}
	<-m.slots
}

// Run calls the export of hook with the JSON envelope and decodes the result.
// An instance that traps, times out or misbehaves is discarded.
func (m *Module) Run(ctx context.Context, hook extension.Hook, in *extension.Input) (result *extension.Result, runErr error) {
	started := time.Now()
	var input, out []byte
	defer func() {
		d := time.Since(started)
		m.metricsMu.Lock()
		defer m.metricsMu.Unlock()
		m.metrics.Calls++
		m.metrics.TotalDuration += d
		m.metrics.MaxDuration = max(m.metrics.MaxDuration, d)
		m.metrics.InputBytes += uint64(len(input))
		m.metrics.OutputBytes += uint64(len(out))
		if runErr != nil {
			m.metrics.Errors++
		}
		if errors.Is(runErr, extension.ErrSaturated) {
			m.metrics.Saturated++
		}
		if result != nil && result.Op == extension.OpAbort {
			m.metrics.Aborts++
		}
	}()
	input, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	inst, err := m.acquire(ctx)
	if err != nil {
		return nil, err
	}
	healthy := false
	defer func() { m.release(inst, healthy) }()
	fn := inst.ExportedFunction(hook.Export())
	if fn == nil {
		return nil, fmt.Errorf("module does not export %s", hook.Export())
	}
	ctx = withCall(ctx)
	r, err := inst.ExportedFunction("alloc").Call(ctx, uint64(len(input)))
	if err != nil {
		return nil, fmt.Errorf("alloc: %w", err)
	}
	ptr := uint32(r[0])
	if !inst.Memory().Write(ptr, input) {
		return nil, errors.New("alloc returned memory out of range")
	}
	r, err = fn.Call(ctx, uint64(ptr), uint64(len(input)))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", hook.Export(), err)
	}
	outPtr, outLen := uint32(r[0]>>32), uint32(r[0])
	if int64(outLen) > int64(m.maxOutput) {
		return nil, fmt.Errorf("result exceeds %d bytes", m.maxOutput)
	}
	if outLen > 0 {
		view, ok := inst.Memory().Read(outPtr, outLen)
		if !ok {
			return nil, errors.New("result is out of memory range")
		}
		out = append([]byte(nil), view...)
	}
	healthy = true
	if len(out) == 0 {
		return &extension.Result{Op: extension.OpContinue}, nil
	}
	var res extension.Result
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		return nil, fmt.Errorf("decode result: %w", err)
	}
	if dec.More() {
		return nil, errors.New("result has trailing data")
	}
	return &res, nil
}

// Close releases the runtime and every instance.
func (m *Module) Close(ctx context.Context) error {
	var err error
	m.closeOnce.Do(func() { err = m.runtime.Close(ctx) })
	return err
}
