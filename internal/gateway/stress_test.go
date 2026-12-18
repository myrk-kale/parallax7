package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrk-kale/parallax7/internal/config"
	"github.com/myrk-kale/parallax7/internal/gateway"
	"github.com/myrk-kale/parallax7/internal/wasm"
	"github.com/myrk-kale/parallax7/internal/wasmtest"
)

// stressGateway reuses the real WASI guest and production config loader.
func stressGateway(b *testing.B, upstream string, limits map[string]any, ext map[string]any) (*httptest.Server, *wasm.Module) {
	b.Helper()
	guest := wasmtest.Guest(b)
	ext["module"] = guest
	doc := map[string]any{"version": 1, "limits": limits, "extensions": []any{ext}}
	raw, err := json.Marshal(doc)
	if err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(b.TempDir(), "stress.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		b.Fatal(err)
	}
	target, err := url.Parse(upstream)
	if err != nil {
		b.Fatal(err)
	}
	names := map[string]bool{"openai": true}
	settings, err := config.Load(context.Background(), path, names, config.Options{Cache: wasmtest.Cache(), Logf: func(string, ...any) {}})
	if err != nil {
		b.Fatal(err)
	}
	srv := httptest.NewServer(gateway.New(map[string]*url.URL{"openai": target}, settings.Plan))
	b.Cleanup(func() { srv.Close(); _ = settings.Plan.Close() })
	return srv, settings.Modules[0]
}

func reportStress(b *testing.B, samples []time.Duration) {
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	for _, p := range []int{50, 95, 99} {
		if len(samples) == 0 {
			return
		}
		i := (p*len(samples)+99)/100 - 1
		if i >= len(samples) {
			i = len(samples) - 1
		}
		b.ReportMetric(float64(samples[i].Nanoseconds()), fmt.Sprintf("p%d-ns", p))
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	b.ReportMetric(float64(m.HeapAlloc), "heap-B")
	b.ReportMetric(float64(m.TotalAlloc), "total-alloc-B")
}

func BenchmarkStressSlowSSEClient(b *testing.B) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		for i := 0; i < 64; i++ {
			fmt.Fprint(w, "data: hello\n\n")
			f.Flush()
		}
	}))
	defer up.Close()
	gw, _ := stressGateway(b, up.URL, map[string]any{"messageBytes": 4096}, map[string]any{"id": "sse", "hooks": []string{"onMessage"}, "permissions": []string{"response.messages.read", "response.messages.write"}, "framings": []string{"sse"}, "config": map[string]any{"actions": map[string]any{"onMessage": map[string]any{"kind": "upper"}}}})
	client := &http.Client{Timeout: 10 * time.Second}
	samples := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		r, err := client.Post(gw.URL+"/openai/v1/responses", "application/json", strings.NewReader(`{"stream":true}`))
		if err != nil {
			b.Fatal(err)
		}
		if r.StatusCode != http.StatusOK {
			b.Fatalf("SSE status = %d", r.StatusCode)
		}
		buf := make([]byte, 128)
		var body strings.Builder
		for {
			n, e := r.Body.Read(buf)
			body.Write(buf[:n])
			if e == io.EOF {
				break
			}
			if e != nil {
				b.Fatal(e)
			}
			time.Sleep(100 * time.Microsecond)
		}
		r.Body.Close()
		if !strings.Contains(body.String(), "data: HELLO") {
			b.Fatalf("SSE transform missing: %q", body.String())
		}
		samples = append(samples, time.Since(start))
	}
	b.StopTimer()
	reportStress(b, samples)
}

func BenchmarkStressLargeBody(b *testing.B) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		last := byte(0)
		if len(body) != 0 {
			last = body[len(body)-1]
		}
		_, _ = fmt.Fprintf(w, "%d:%c", len(body), last)
	}))
	defer up.Close()
	gw, _ := stressGateway(b, up.URL, map[string]any{"bodyBytes": 8 << 20}, map[string]any{"id": "body", "hooks": []string{"onRequestBody"}, "permissions": []string{"request.body.read", "request.body.write"}, "limits": map[string]any{"timeoutMs": 10000}, "config": map[string]any{"actions": map[string]any{"onRequestBody": map[string]any{"kind": "appendBody", "text": "!"}}}})
	payload := strings.Repeat("x", 4<<20)
	client := &http.Client{Timeout: 20 * time.Second}
	samples := make([]time.Duration, 0, b.N)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		req, _ := http.NewRequest("POST", gw.URL+"/openai/large", strings.NewReader(payload))
		resp, err := client.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || string(body) != fmt.Sprintf("%d:!", len(payload)+1) {
			b.Fatalf("body result status=%d body=%q err=%v", resp.StatusCode, body, readErr)
		}
		samples = append(samples, time.Since(start))
	}
	b.StopTimer()
	reportStress(b, samples)
}

func BenchmarkStressWasmPoolExhausted(b *testing.B) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer up.Close()
	gw, module := stressGateway(b, up.URL, nil, map[string]any{"id": "pool", "hooks": []string{"onRequest"}, "permissions": []string{}, "failurePolicy": "open", "limits": map[string]any{"timeoutMs": 50, "instances": 1}, "config": map[string]any{"actions": map[string]any{"onRequest": map[string]any{"kind": "loop"}}}})
	client := &http.Client{Timeout: 2 * time.Second}
	samples := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		var wg sync.WaitGroup
		for j := 0; j < 8; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, e := client.Get(gw.URL + "/openai/pool")
				if e != nil {
					b.Errorf("pool request: %v", e)
					return
				}
				body, readErr := io.ReadAll(r.Body)
				r.Body.Close()
				if readErr != nil || r.StatusCode != http.StatusOK || string(body) != "ok" {
					b.Errorf("pool response status=%d body=%q err=%v", r.StatusCode, body, readErr)
				}
			}()
		}
		wg.Wait()
		samples = append(samples, time.Since(start))
		if module.Metrics().Saturated == 0 {
			b.Fatal("guest pool saturation was not recorded")
		}
	}
	b.StopTimer()
	reportStress(b, samples)
}

func BenchmarkStressWasmTrap(b *testing.B) {
	up := httptest.NewServer(http.NotFoundHandler())
	defer up.Close()
	gw, module := stressGateway(b, up.URL, nil, map[string]any{"id": "trap", "hooks": []string{"onRequest"}, "permissions": []string{}, "failurePolicy": "open", "config": map[string]any{"actions": map[string]any{"onRequest": map[string]any{"kind": "panic"}}}})
	client := &http.Client{Timeout: 2 * time.Second}
	samples := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		r, e := client.Get(gw.URL + "/openai/trap")
		if e != nil {
			b.Fatal(e)
		}
		body, readErr := io.ReadAll(r.Body)
		r.Body.Close()
		if readErr != nil || r.StatusCode != http.StatusNotFound || string(body) != "404 page not found\n" {
			b.Fatalf("trap passthrough status=%d body=%q err=%v", r.StatusCode, body, readErr)
		}
		samples = append(samples, time.Since(start))
		if module.Metrics().Errors == 0 {
			b.Fatal("guest trap was not recorded")
		}
	}
	b.StopTimer()
	reportStress(b, samples)
}
