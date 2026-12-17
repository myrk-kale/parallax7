package wasm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"

	"github.com/myrk-kale/parallax7/internal/extension"
)

const (
	hostModule      = "parallax"
	maxLogBytes     = 1024
	logsPerSecond   = 50
	maxFetchRequest = 8 << 20
	maxFetchBody    = 8 << 20
)

type callKey struct{}

// call holds per-call host state, such as a pending fetch response.
type call struct {
	pending []byte
}

func withCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, callKey{}, &call{})
}

func callFrom(ctx context.Context) *call {
	c, _ := ctx.Value(callKey{}).(*call)
	if c == nil {
		return &call{}
	}
	return c
}

type host struct {
	id     string
	config []byte
	hosts  map[string]bool
	logf   func(string, ...any)
	client *http.Client

	mu        sync.Mutex
	logWindow time.Time
	logCount  int
}

func newHost(opts Options) *host {
	h := &host{id: opts.ID, config: opts.Config, logf: opts.Logf}
	if len(opts.FetchHosts) > 0 {
		h.hosts = map[string]bool{}
		for _, name := range opts.FetchHosts {
			h.hosts[strings.ToLower(name)] = true
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		h.client = &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return h
}

func (h *host) provides(name string) bool {
	switch name {
	case "config_len", "config_read", "log":
		return true
	case "fetch", "fetch_read":
		return h.hosts != nil
	}
	return false
}

func (h *host) instantiate(ctx context.Context, rt wazero.Runtime) error {
	b := rt.NewHostModuleBuilder(hostModule)
	b.NewFunctionBuilder().WithFunc(func() uint32 { return uint32(len(h.config)) }).Export("config_len")
	b.NewFunctionBuilder().WithFunc(func(_ context.Context, m api.Module, ptr uint32) {
		if !m.Memory().Write(ptr, h.config) {
			panic(errors.New("config_read: pointer out of range"))
		}
	}).Export("config_read")
	b.NewFunctionBuilder().WithFunc(func(_ context.Context, m api.Module, ptr, length uint32) {
		h.log(m, ptr, length)
	}).Export("log")
	if h.hosts != nil {
		b.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, ptr, length uint32) uint32 {
			c := callFrom(ctx)
			c.pending = h.fetch(ctx, m, ptr, length)
			return uint32(len(c.pending))
		}).Export("fetch")
		b.NewFunctionBuilder().WithFunc(func(ctx context.Context, m api.Module, ptr uint32) {
			c := callFrom(ctx)
			if !m.Memory().Write(ptr, c.pending) {
				panic(errors.New("fetch_read: pointer out of range"))
			}
			c.pending = nil
		}).Export("fetch_read")
	}
	_, err := b.Instantiate(ctx)
	return err
}

func (h *host) log(m api.Module, ptr, length uint32) {
	if h.logf == nil {
		return
	}
	if length > maxLogBytes {
		length = maxLogBytes
	}
	view, ok := m.Memory().Read(ptr, length)
	if !ok {
		panic(errors.New("log: pointer out of range"))
	}
	h.mu.Lock()
	now := time.Now()
	if now.Sub(h.logWindow) >= time.Second {
		h.logWindow, h.logCount = now, 0
	}
	h.logCount++
	allowed := h.logCount <= logsPerSecond
	h.mu.Unlock()
	if !allowed {
		return
	}
	line := strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(string(view), "?"))
	h.logf("extension %q: %s", h.id, line)
}

type fetchRequest struct {
	Method  string          `json:"method"`
	URL     string          `json:"url"`
	Headers http.Header     `json:"headers"`
	Body    *extension.Body `json:"body"`
}

type fetchResponse struct {
	Status  int             `json:"status,omitempty"`
	Headers http.Header     `json:"headers,omitempty"`
	Body    *extension.Body `json:"body,omitempty"`
	Error   string          `json:"error,omitempty"`
}

func (h *host) fetch(ctx context.Context, m api.Module, ptr, length uint32) []byte {
	resp := h.doFetch(ctx, m, ptr, length)
	out, _ := json.Marshal(resp)
	return out
}

func (h *host) doFetch(ctx context.Context, m api.Module, ptr, length uint32) fetchResponse {
	if length > maxFetchRequest {
		return fetchResponse{Error: "request too large"}
	}
	view, ok := m.Memory().Read(ptr, length)
	if !ok {
		panic(errors.New("fetch: pointer out of range"))
	}
	var req fetchRequest
	if err := json.Unmarshal(view, &req); err != nil {
		return fetchResponse{Error: "invalid request"}
	}
	u, err := url.Parse(req.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return fetchResponse{Error: "invalid url"}
	}
	if !h.allowed(u) {
		return fetchResponse{Error: "host not allowed"}
	}
	body, err := req.Body.Bytes()
	if err != nil {
		return fetchResponse{Error: "invalid body"}
	}
	if req.Method == "" {
		req.Method = http.MethodGet
	}
	hr, err := http.NewRequestWithContext(ctx, req.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		return fetchResponse{Error: "invalid request"}
	}
	for name, values := range req.Headers {
		for _, v := range values {
			hr.Header.Add(name, v)
		}
	}
	res, err := h.client.Do(hr)
	if err != nil {
		return fetchResponse{Error: "request failed"}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxFetchBody+1))
	if err != nil {
		return fetchResponse{Error: "read failed"}
	}
	if len(data) > maxFetchBody {
		return fetchResponse{Error: "response too large"}
	}
	return fetchResponse{Status: res.StatusCode, Headers: res.Header, Body: extension.NewBody(data)}
}

func (h *host) allowed(u *url.URL) bool {
	return h.hosts[strings.ToLower(u.Host)] || (u.Port() == "" && h.hosts[strings.ToLower(u.Hostname())])
}
