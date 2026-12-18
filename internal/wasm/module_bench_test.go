package wasm

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/myrk-kale/parallax7/internal/extension"
	"github.com/myrk-kale/parallax7/internal/wasmtest"
)

// BenchmarkRun measures the JSON envelope, pool checkout and guest call for a
// minimal no-op policy. Build the guest before timing so compilation is excluded.
func BenchmarkRun(b *testing.B) {
	code := wasmtest.Read(b, wasmtest.Guest(b))
	m, err := Load(context.Background(), code, Options{ID: "bench", Instances: 4, Config: []byte(`{"actions":{}}`)})
	if err != nil {
		b.Fatal(err)
	}
	defer m.Close(context.Background())
	in := &extension.Input{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := m.Run(context.Background(), extension.OnRequest, in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRunLatencyPercentiles(b *testing.B) {
	code := wasmtest.Read(b, wasmtest.Guest(b))
	m, err := Load(context.Background(), code, Options{ID: "percentiles", Config: []byte(`{"actions":{}}`)})
	if err != nil {
		b.Fatal(err)
	}
	defer m.Close(context.Background())
	samples := make([]time.Duration, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range samples {
		start := time.Now()
		_, err := m.Run(context.Background(), extension.OnRequest, &extension.Input{})
		if err != nil {
			b.Fatal(err)
		}
		samples[i] = time.Since(start)
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	for _, p := range []int{50, 95, 99} {
		idx := (p*len(samples)+99)/100 - 1
		if idx < 0 {
			idx = 0
		}
		b.ReportMetric(float64(samples[idx].Nanoseconds()), fmt.Sprintf("p%d-ns", p))
	}
}

// BenchmarkCompileLoad separates cold compile/validation from steady-state calls.
func BenchmarkCompileLoad(b *testing.B) {
	code := wasmtest.Read(b, wasmtest.Guest(b))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		m, err := Load(context.Background(), code, Options{ID: "bench", Config: []byte(`{"actions":{}}`)})
		if err != nil {
			b.Fatal(err)
		}
		_ = m.Close(context.Background())
	}
}
