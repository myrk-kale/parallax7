// Package config loads the JSON configuration that enables extensions.
package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tetratelabs/wazero"

	"github.com/myrk-kale/parallax7/internal/builtin"
	"github.com/myrk-kale/parallax7/internal/extension"
	"github.com/myrk-kale/parallax7/internal/wasm"
)

// Version is the configuration format version.
const Version = 1

const (
	defaultTimeout   = time.Second
	defaultMemoryMiB = 128
	defaultInstances = 4
	maxTimeout       = 10 * time.Minute
	maxMemoryMiB     = 4096
	maxInstances     = 256
)

// File is the JSON document.
type File struct {
	Version    int         `json:"version"`
	Port       *int        `json:"port"`
	ReadyFile  string      `json:"readyFile"`
	Limits     Limits      `json:"limits"`
	Extensions []Extension `json:"extensions"`
}

// Limits bound what the gateway holds for extensions.
type Limits struct {
	BodyBytes    int64 `json:"bodyBytes"`
	MessageBytes int   `json:"messageBytes"`
	MaxInFlight  int   `json:"maxInFlight"`
}

// Extension configures one module or built-in extension.
type Extension struct {
	ID            string          `json:"id"`
	Module        string          `json:"module"`
	Builtin       string          `json:"builtin"`
	SHA256        string          `json:"sha256"`
	Priority      int             `json:"priority"`
	Required      bool            `json:"required"`
	Match         *Match          `json:"match"`
	Hooks         []string        `json:"hooks"`
	Framings      []string        `json:"framings"`
	SSEEvents     []string        `json:"sseEvents"`
	Permissions   []string        `json:"permissions"`
	Capabilities  Capabilities    `json:"capabilities"`
	Config        json.RawMessage `json:"config"`
	Limits        ModuleLimits    `json:"limits"`
	FailurePolicy string          `json:"failurePolicy"`
}

// Match restricts where an extension runs.
type Match struct {
	Routes  []string `json:"routes"`
	Methods []string `json:"methods"`
	Paths   []string `json:"paths"`
}

// Capabilities grant host functions.
type Capabilities struct {
	Fetch *Fetch `json:"fetch"`
}

// Fetch allows HTTP requests to listed hosts.
type Fetch struct {
	Hosts []string `json:"hosts"`
}

// ModuleLimits bound one module.
type ModuleLimits struct {
	TimeoutMs int `json:"timeoutMs"`
	MemoryMiB int `json:"memoryMiB"`
	Instances int `json:"instances"`
}

// Settings is a loaded configuration.
type Settings struct {
	Port      int
	ReadyFile string
	Plan      *extension.Plan
	Modules   []*wasm.Module
}

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	methodPattern = regexp.MustCompile(`^[A-Z]+$`)
)

// Parse decodes and validates a configuration document without loading
// modules. Unknown fields are errors.
func Parse(data []byte, routes map[string]bool) (*File, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if dec.More() {
		return nil, errors.New("decode config: trailing data")
	}
	if f.Version != Version {
		return nil, fmt.Errorf("config version must be %d", Version)
	}
	if f.Port != nil && (*f.Port < 0 || *f.Port > 65535) {
		return nil, errors.New("port must be between 0 and 65535")
	}
	if f.Limits.BodyBytes < 0 || f.Limits.MessageBytes < 0 || f.Limits.MaxInFlight < 0 {
		return nil, errors.New("limits must not be negative")
	}
	seen := map[string]bool{}
	for i := range f.Extensions {
		e := &f.Extensions[i]
		if !idPattern.MatchString(e.ID) {
			return nil, fmt.Errorf("extension %d: invalid id %q", i, e.ID)
		}
		if seen[e.ID] {
			return nil, fmt.Errorf("duplicate extension id %q", e.ID)
		}
		seen[e.ID] = true
		if err := e.validate(routes); err != nil {
			return nil, fmt.Errorf("extension %q: %w", e.ID, err)
		}
	}
	return &f, nil
}

func (e *Extension) validate(routes map[string]bool) error {
	if e.Module != "" && e.Builtin != "" {
		return errors.New("module and builtin cannot both be set")
	}
	if e.Module == "" && e.Builtin == "" {
		return errors.New("module or builtin is required")
	}
	if e.Builtin != "" {
		return e.validateBuiltin(routes)
	}
	if e.SHA256 != "" {
		if b, err := hex.DecodeString(e.SHA256); err != nil || len(b) != sha256.Size {
			return errors.New("sha256 must be 64 hexadecimal characters")
		}
	}
	if len(e.Hooks) == 0 {
		return errors.New("hooks are required")
	}
	if e.Match != nil {
		for name, list := range map[string][]string{"routes": e.Match.Routes, "methods": e.Match.Methods, "paths": e.Match.Paths} {
			if list != nil && len(list) == 0 {
				return fmt.Errorf("match.%s must not be empty", name)
			}
		}
		for _, r := range e.Match.Routes {
			if routes != nil && !routes[r] {
				return fmt.Errorf("unknown route %q", r)
			}
		}
		for _, m := range e.Match.Methods {
			if !methodPattern.MatchString(m) {
				return fmt.Errorf("invalid method %q", m)
			}
		}
		for _, p := range e.Match.Paths {
			if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "?#") {
				return fmt.Errorf("invalid path %q", p)
			}
		}
	}
	switch e.FailurePolicy {
	case "", "closed", "open":
	default:
		return fmt.Errorf("failurePolicy must be open or closed")
	}
	if e.Capabilities.Fetch != nil && len(e.Capabilities.Fetch.Hosts) == 0 {
		return errors.New("capabilities.fetch.hosts must not be empty")
	}
	if e.Capabilities.Fetch != nil {
		for _, h := range e.Capabilities.Fetch.Hosts {
			if h == "" || strings.ContainsAny(h, "/?#@ ") {
				return fmt.Errorf("invalid fetch host %q", h)
			}
		}
	}
	if e.Config != nil && !json.Valid(e.Config) {
		return errors.New("config must be valid JSON")
	}
	l := e.Limits
	if l.TimeoutMs < 0 || time.Duration(l.TimeoutMs)*time.Millisecond > maxTimeout {
		return fmt.Errorf("limits.timeoutMs must be between 1 and %d", maxTimeout.Milliseconds())
	}
	if l.MemoryMiB < 0 || l.MemoryMiB > maxMemoryMiB {
		return fmt.Errorf("limits.memoryMiB must be between 1 and %d", maxMemoryMiB)
	}
	if l.Instances < 0 || l.Instances > maxInstances {
		return fmt.Errorf("limits.instances must be between 1 and %d", maxInstances)
	}
	_, err := e.extension(nil)
	return err
}

func (e *Extension) validateBuiltin(routes map[string]bool) error {
	if _, ok := builtin.Lookup(e.Builtin); !ok {
		return fmt.Errorf("unknown built-in extension %q", e.Builtin)
	}
	if e.SHA256 != "" {
		return errors.New("sha256 is not supported for built-in extensions")
	}
	if e.Capabilities.Fetch != nil {
		return errors.New("capabilities.fetch is not supported for built-in extensions")
	}
	switch e.FailurePolicy {
	case "", "closed", "open":
	default:
		return fmt.Errorf("failurePolicy must be open or closed")
	}
	if e.Match != nil {
		for name, list := range map[string][]string{"routes": e.Match.Routes, "methods": e.Match.Methods, "paths": e.Match.Paths} {
			if list != nil && len(list) == 0 {
				return fmt.Errorf("match.%s must not be empty", name)
			}
		}
		for _, r := range e.Match.Routes {
			if routes != nil && !routes[r] {
				return fmt.Errorf("unknown route %q", r)
			}
		}
		for _, m := range e.Match.Methods {
			if !methodPattern.MatchString(m) {
				return fmt.Errorf("invalid method %q", m)
			}
		}
		for _, p := range e.Match.Paths {
			if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "?#") {
				return fmt.Errorf("invalid path %q", p)
			}
		}
	}
	if e.Config != nil && !json.Valid(e.Config) {
		return errors.New("config must be valid JSON")
	}
	if e.Limits.TimeoutMs < 0 || time.Duration(e.Limits.TimeoutMs)*time.Millisecond > maxTimeout {
		return fmt.Errorf("limits.timeoutMs must be between 1 and %d", maxTimeout.Milliseconds())
	}
	if _, err := e.builtinActivation(); err != nil {
		return err
	}
	return nil
}

func (e *Extension) builtinActivation() (builtin.Activation, error) {
	act := builtin.Activation{
		ID:   e.ID,
		Name: e.Builtin,
	}
	if e.Priority != 0 {
		p := e.Priority
		act.Priority = &p
	}
	if e.FailurePolicy != "" {
		open := e.FailurePolicy == "open"
		act.FailOpen = &open
	}
	if e.Match != nil && len(e.Match.Routes) > 0 {
		act.Routes = append([]string(nil), e.Match.Routes...)
	}
	if len(e.Config) > 0 {
		var params map[string]any
		if err := json.Unmarshal(e.Config, &params); err != nil {
			return builtin.Activation{}, fmt.Errorf("config for built-in extension must be a JSON object: %w", err)
		}
		act.Params = params
	}
	return act, nil
}

// extension converts the configuration into a pipeline participant.
func (e *Extension) extension(runner extension.Runner) (*extension.Extension, error) {
	x := &extension.Extension{
		ID:          e.ID,
		Priority:    e.Priority,
		Required:    e.Required,
		FailOpen:    e.FailurePolicy == "open",
		Timeout:     defaultTimeout,
		Hooks:       map[extension.Hook]bool{},
		Permissions: map[extension.Permission]bool{},
		Runner:      runner,
	}
	if e.Limits.TimeoutMs > 0 {
		x.Timeout = time.Duration(e.Limits.TimeoutMs) * time.Millisecond
	}
	if e.Match != nil {
		x.Match = extension.Match{Routes: set(e.Match.Routes), Methods: set(e.Match.Methods), Paths: set(e.Match.Paths)}
	}
	for _, h := range e.Hooks {
		hook := extension.Hook(h)
		if !hook.Valid() {
			return nil, fmt.Errorf("unknown hook %q", h)
		}
		x.Hooks[hook] = true
	}
	for _, p := range e.Permissions {
		perm := extension.Permission(p)
		if !perm.Valid() {
			return nil, fmt.Errorf("unknown permission %q", p)
		}
		x.Permissions[perm] = true
	}
	streams := x.Hooks[extension.OnMessage] || x.Hooks[extension.OnStreamEnd]
	if e.Framings != nil || streams {
		x.Framings = map[extension.Framing]bool{}
		list := e.Framings
		if list == nil {
			list = []string{string(extension.SSE), string(extension.NDJSON), string(extension.WebSocket)}
		}
		if len(list) == 0 {
			return nil, errors.New("framings must not be empty")
		}
		for _, f := range list {
			fr := extension.Framing(f)
			if !fr.Valid() {
				return nil, fmt.Errorf("unknown framing %q", f)
			}
			x.Framings[fr] = true
		}
	}
	if e.SSEEvents != nil {
		if len(e.SSEEvents) == 0 {
			return nil, errors.New("sseEvents must not be empty")
		}
		x.SSEEvents = set(e.SSEEvents)
	}
	// Validate against the pipeline rules with a placeholder runner.
	probe := *x
	if probe.Runner == nil {
		probe.Runner = extension.RunnerFunc(func(context.Context, extension.Hook, *extension.Input) (*extension.Result, error) { return nil, nil })
	}
	if _, err := extension.NewPlan([]*extension.Extension{&probe}, extension.Limits{}); err != nil {
		if inner := errors.Unwrap(err); inner != nil {
			return nil, inner
		}
		return nil, err
	}
	return x, nil
}

func set(list []string) map[string]bool {
	if list == nil {
		return nil
	}
	m := make(map[string]bool, len(list))
	for _, v := range list {
		m[v] = true
	}
	return m
}

// Load reads the configuration at path, loads and checks every module and
// returns a ready plan. Module paths are relative to the configuration file.
func Load(ctx context.Context, path string, routes map[string]bool, opts Options) (*Settings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	f, err := Parse(data, routes)
	if err != nil {
		return nil, err
	}
	if opts.Routes == nil {
		opts.Routes = routes
	}
	return f.Build(ctx, filepath.Dir(path), opts)
}

// Options tune how modules and built-in extensions are loaded.
type Options struct {
	// Logf receives extension failures and module log lines.
	Logf func(string, ...any)
	// WasmDebug enables bounded guest stderr output.
	WasmDebug bool
	// Cache shares compiled modules. When nil, Build creates one per plan.
	Cache wazero.CompilationCache
	// Routes lists valid route names for built-in extension validation.
	Routes map[string]bool
	// Builtins appends CLI/preset built-in extension activations to the plan.
	Builtins []builtin.Activation
}

// Build loads the modules and built-in extensions of a parsed configuration.
// Relative module and fixture paths are resolved from dir.
func (f *File) Build(ctx context.Context, dir string, opts Options) (*Settings, error) {
	logf := opts.Logf
	cache := opts.Cache
	ownCache := cache == nil
	if ownCache {
		cache = wazero.NewCompilationCache()
	}
	var modules []*wasm.Module
	var closers []func() error
	closeAll := func() {
		for _, fn := range closers {
			_ = fn()
		}
		for _, m := range modules {
			_ = m.Close(context.Background())
		}
		if ownCache {
			_ = cache.Close(context.Background())
		}
	}
	limits := extension.Limits{BodyBytes: f.Limits.BodyBytes, MessageBytes: f.Limits.MessageBytes, MaxInFlight: f.Limits.MaxInFlight}
	if limits.MessageBytes <= 0 {
		limits.MessageBytes = extension.DefaultLimits.MessageBytes
	}
	if limits.BodyBytes <= 0 {
		limits.BodyBytes = extension.DefaultLimits.BodyBytes
	}
	var list []*extension.Extension
	for i := range f.Extensions {
		e := &f.Extensions[i]
		if e.Builtin != "" {
			act, err := e.builtinActivation()
			if err != nil {
				closeAll()
				return nil, fmt.Errorf("extension %q: %w", e.ID, err)
			}
			x, closer, err := builtin.Build(act, opts.Routes, builtin.Options{Logf: logf, BaseDir: dir})
			if err != nil {
				closeAll()
				return nil, err
			}
			if closer != nil {
				closers = append(closers, closer)
			}
			if e.Limits.TimeoutMs > 0 {
				x.Timeout = time.Duration(e.Limits.TimeoutMs) * time.Millisecond
			}
			if e.Match != nil {
				if e.Match.Methods != nil {
					x.Match.Methods = set(e.Match.Methods)
				}
				if e.Match.Paths != nil {
					x.Match.Paths = set(e.Match.Paths)
				}
			}
			list = append(list, x)
			continue
		}
		mod, err := e.load(ctx, dir, cache, limits, logf, opts.WasmDebug)
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("extension %q: %w", e.ID, err)
		}
		modules = append(modules, mod)
		x, err := e.extension(mod)
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("extension %q: %w", e.ID, err)
		}
		list = append(list, x)
	}
	for _, act := range opts.Builtins {
		x, closer, err := builtin.Build(act, opts.Routes, builtin.Options{Logf: logf, BaseDir: dir})
		if err != nil {
			closeAll()
			return nil, err
		}
		if closer != nil {
			closers = append(closers, closer)
		}
		list = append(list, x)
	}
	plan, err := extension.NewPlan(list, limits)
	if err != nil {
		closeAll()
		return nil, err
	}
	plan.SetLogger(logf)
	plan.OnClose(func() error { closeAll(); return nil })
	port := 7878
	if f.Port != nil {
		port = *f.Port
	}
	readyFile := f.ReadyFile
	if readyFile != "" && !filepath.IsAbs(readyFile) {
		readyFile = filepath.Join(dir, readyFile)
	}
	return &Settings{Port: port, ReadyFile: readyFile, Plan: plan, Modules: modules}, nil
}

func (e *Extension) load(ctx context.Context, dir string, cache wazero.CompilationCache, limits extension.Limits, logf func(string, ...any), wasmDebug bool) (*wasm.Module, error) {
	path := e.Module
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	code, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read module: %w", err)
	}
	if e.SHA256 != "" {
		sum := sha256.Sum256(code)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), e.SHA256) {
			return nil, errors.New("module sha256 does not match")
		}
	}
	opts := wasm.Options{
		ID:        e.ID,
		Instances: defaultInstances,
		Config:    e.Config,
		Cache:     cache,
		Logf:      logf,
		WasmDebug: wasmDebug,
		MaxOutput: int(limits.BodyBytes) + 2*limits.MessageBytes + (1 << 20),
	}
	opts.MemoryBytes = int64(defaultMemoryMiB) << 20
	if e.Limits.MemoryMiB > 0 {
		opts.MemoryBytes = int64(e.Limits.MemoryMiB) << 20
	}
	if e.Limits.Instances > 0 {
		opts.Instances = e.Limits.Instances
	}
	if e.Capabilities.Fetch != nil {
		opts.FetchHosts = e.Capabilities.Fetch.Hosts
	}
	mod, err := wasm.Load(ctx, code, opts)
	if err != nil {
		return nil, err
	}
	for _, h := range e.Hooks {
		if err := mod.CheckHook(extension.Hook(h)); err != nil {
			_ = mod.Close(context.Background())
			return nil, err
		}
	}
	return mod, nil
}
