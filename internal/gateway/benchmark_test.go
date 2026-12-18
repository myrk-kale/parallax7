package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/myrk-kale/parallax7/internal/config"
	"github.com/myrk-kale/parallax7/internal/extension"
	"github.com/myrk-kale/parallax7/internal/gateway"
	"github.com/myrk-kale/parallax7/internal/wasmtest"
)

type eventRecorder struct {
	*httptest.ResponseRecorder
	first time.Time
}

func (w *eventRecorder) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if w.first.IsZero() && bytes.Contains(w.Body.Bytes(), []byte("\n\n")) {
		w.first = time.Now()
	}
	return n, err
}

func BenchmarkGatewayScenarios(b *testing.B) {
	const events = 100
	const body = `{"tags":[]}`
	sse := strings.Repeat("data: hello\n\n", events)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, sse)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}))
	defer up.Close()
	u, err := url.Parse(up.URL)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, want string
		policy           ext
	}{
		{"direct", "/", body, nil},
		{"empty", "/", body, nil},
		{"headers", "/", body, ext{"hooks": []string{"onRequest"}}},
		{"json", "/", `{"tags":["bench"]}`, ext{"hooks": []string{"onResponseBody"}, "permissions": []string{"response.body.read", "response.body.write"}, "config": map[string]any{"actions": map[string]any{"onResponseBody": act("tag", "text", "bench")}}}},
		{"sse-direct", "/events", sse, nil},
		{"sse-wasm", "/events", strings.Repeat("data: HELLO\n\n", events), ext{"hooks": []string{"onMessage"}, "permissions": []string{"response.messages.read", "response.messages.write"}, "framings": []string{"sse"}, "config": map[string]any{"actions": map[string]any{"onMessage": act("upper")}}}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var plan *extension.Plan
			var settings *config.Settings
			if tc.policy != nil || tc.name == "empty" {
				list := []ext{}
				if tc.policy != nil {
					tc.policy["id"] = "bench"
					tc.policy["module"] = wasmtest.Guest(b)
					list = append(list, tc.policy)
				}
				raw, err := json.Marshal(map[string]any{"version": 1, "extensions": list})
				if err != nil {
					b.Fatal(err)
				}
				file, err := config.Parse(raw, map[string]bool{"openai": true})
				if err != nil {
					b.Fatal(err)
				}
				settings, err = file.Build(context.Background(), ".", config.Options{Cache: wasmtest.Cache()})
				if err != nil {
					b.Fatal(err)
				}
				plan = settings.Plan
				defer plan.Close()
			}
			h := gateway.New(map[string]*url.URL{"openai": u}, plan)
			req := httptest.NewRequest("GET", "/openai"+tc.path, nil)
			samples := make([]time.Duration, b.N)
			var first, total time.Duration
			b.ReportAllocs()
			b.ResetTimer()
			for i := range samples {
				w := &eventRecorder{ResponseRecorder: httptest.NewRecorder()}
				start := time.Now()
				h.ServeHTTP(w, req)
				samples[i] = time.Since(start)
				total += samples[i]
				if w.Code != 200 || w.Body.String() != tc.want {
					b.Fatalf("unexpected response %d %.80s", w.Code, w.Body.String())
				}
				if tc.path == "/events" {
					if w.first.IsZero() {
						b.Fatal("missing first event")
					}
					first += w.first.Sub(start)
				}
			}
			b.StopTimer()
			if tc.policy != nil {
				m := settings.Modules[0].Metrics()
				wantCalls := uint64(b.N)
				if tc.path == "/events" {
					wantCalls *= events
				}
				if m.Calls != wantCalls || m.Errors != 0 {
					b.Fatalf("guest metrics: %+v", m)
				}
			}
			slices.Sort(samples)
			for _, p := range []int{50, 95, 99} {
				b.ReportMetric(float64(samples[(b.N*p-1)/100]), fmt.Sprintf("p%d-ns", p))
			}
			b.ReportMetric(float64(b.N)/total.Seconds(), "req/s")
			if first > 0 {
				b.ReportMetric(float64(first)/float64(b.N), "ns/first-event")
				b.ReportMetric(float64(total)/float64(b.N*events), "ns/event")
			}
		})
	}
}
