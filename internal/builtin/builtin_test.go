package builtin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/myrk-kale/parallax7/internal/builtin"
	"github.com/myrk-kale/parallax7/internal/extension"
)

func buildTestExt(t *testing.T, act builtin.Activation, opts builtin.Options) (*extension.Extension, func() error) {
	t.Helper()
	ext, closer, err := builtin.Build(act, nil, opts)
	if err != nil {
		t.Fatalf("Build(%+v): %v", act, err)
	}
	if closer != nil {
		t.Cleanup(func() { _ = closer() })
	}
	return ext, closer
}

func runRequestBody(t *testing.T, ext *extension.Extension, route, path string, body []byte) (*extension.Reply, *extension.RequestState, *extension.Failure) {
	t.Helper()
	plan, err := extension.NewPlan([]*extension.Extension{ext}, extension.Limits{})
	if err != nil {
		t.Fatalf("NewPlan: %v", err)
	}
	parts := plan.Select(route, http.MethodPost, path)
	if len(parts) == 0 {
		t.Fatalf("extension did not match route %q", route)
	}
	x := plan.Begin(route, parts)
	st := &extension.RequestState{
		Method:  http.MethodPost,
		Path:    path,
		Header:  http.Header{"Content-Type": {"application/json"}},
		Body:    body,
		HasBody: true,
	}
	reply, fail := x.Request(context.Background(), extension.OnRequestBody, st)
	return reply, st, fail
}

func TestParseSpecsAndParams(t *testing.T) {
	acts, err := builtin.ParseSpecs("secrets,compact")
	if err != nil || len(acts) != 2 || acts[0].Name != "secrets" || acts[1].Name != "compact" {
		t.Fatalf("ParseSpecs multi = %+v, %v", acts, err)
	}

	acts, err = builtin.ParseSpecs("compact:max_tokens=180000,mode=inject,bypass_compaction=false")
	if err != nil || len(acts) != 1 {
		t.Fatalf("ParseSpecs inline = %+v, %v", acts, err)
	}
	if acts[0].Params["max_tokens"] != 180000 || acts[0].Params["mode"] != "inject" || acts[0].Params["bypass_compaction"] != false {
		t.Fatalf("unexpected params: %+v", acts[0].Params)
	}

	if err := builtin.ApplyParam(&acts[0], "routes", "anthropic,openai"); err != nil {
		t.Fatal(err)
	}
	if len(acts[0].Routes) != 2 || acts[0].Routes[0] != "anthropic" {
		t.Fatalf("routes = %+v", acts[0].Routes)
	}

	if _, err := builtin.ParseSpecs("nonexistent"); err == nil {
		t.Fatal("expected error for unknown extension")
	}
	if err := builtin.ApplyParam(&acts[0], "unknown_param", "1"); err == nil {
		t.Fatal("expected error for unknown param")
	}
}

func TestCompactErrorAndBypassAndInject(t *testing.T) {
	ext, _ := buildTestExt(t, builtin.Activation{
		Name:   "compact",
		Params: map[string]any{"max_tokens": 50, "mode": "error"},
	}, builtin.Options{})

	// Small request passes through.
	small := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]}`)
	reply, _, fail := runRequestBody(t, ext, "anthropic", "/v1/messages", small)
	if fail != nil || reply != nil {
		t.Fatalf("small request should pass: reply=%+v fail=%v", reply, fail)
	}

	// Oversized request triggers provider-native 400 context overflow.
	bigContent := strings.Repeat("token ", 60)
	big, _ := json.Marshal(map[string]any{
		"model":    "claude-sonnet-4-5",
		"messages": []any{map[string]any{"role": "user", "content": bigContent}},
	})
	reply, _, fail = runRequestBody(t, ext, "anthropic", "/v1/messages", big)
	if fail != nil || reply == nil || reply.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 compact trigger, got reply=%+v fail=%v", reply, fail)
	}
	if !strings.Contains(string(reply.Body), "prompt is too long") {
		t.Fatalf("anthropic error body = %s", reply.Body)
	}
	if reply.Header.Get("X-Parallax-Compact-Triggered") != "true" {
		t.Fatalf("missing compact header: %+v", reply.Header)
	}

	// OpenAI route uses context_length_exceeded code.
	reply, _, fail = runRequestBody(t, ext, "openai", "/v1/responses", big)
	if fail != nil || reply == nil || reply.Status != http.StatusBadRequest || !strings.Contains(string(reply.Body), "context_length_exceeded") {
		t.Fatalf("openai error = %+v fail=%v", reply, fail)
	}

	// Compaction turn itself is bypassed so harness can summarize.
	compactTurn, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5",
		"messages": []any{
			map[string]any{"role": "user", "content": bigContent},
			map[string]any{"role": "user", "content": "Please summarize this conversation concisely."},
		},
	})
	reply, _, fail = runRequestBody(t, ext, "anthropic", "/v1/messages", compactTurn)
	if fail != nil || reply != nil {
		t.Fatalf("compaction prompt should bypass: reply=%+v fail=%v", reply, fail)
	}

	// Inject mode appends instruction instead of returning 400.
	injectExt, _ := buildTestExt(t, builtin.Activation{
		Name:   "compact",
		Params: map[string]any{"max_tokens": 50, "mode": "inject", "instruction": "COMPACT NOW"},
	}, builtin.Options{})
	reply, st, fail := runRequestBody(t, injectExt, "anthropic", "/v1/messages", big)
	if fail != nil || reply != nil || !st.BodyChanged || !strings.Contains(string(st.Body), "COMPACT NOW") {
		t.Fatalf("inject mode failed: reply=%+v changed=%v body=%s fail=%v", reply, st.BodyChanged, st.Body, fail)
	}
}

func TestSecretsBlockRedactAndAllow(t *testing.T) {
	blockExt, _ := buildTestExt(t, builtin.Activation{Name: "secrets"}, builtin.Options{})

	// Safe placeholder does not trigger.
	safeBody, _ := json.Marshal(map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "API_KEY=your_api_key_here\nhello world"}},
	})
	if reply, _, fail := runRequestBody(t, blockExt, "openai", "/v1/chat/completions", safeBody); fail != nil || reply != nil {
		t.Fatalf("safe body triggered secrets: reply=%+v fail=%v", reply, fail)
	}

	// Real .env secret + GitHub token + PEM key are blocked and never echoed.
	secretValue := "ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"
	envSecret := "DATABASE_URL=postgres://admin:SuperSecretPass99@db.internal:5432/prod\nJWT_SECRET=real_prod_secret_987654321"
	leakBody, _ := json.Marshal(map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": envSecret + "\n" + secretValue}},
	})
	reply, _, fail := runRequestBody(t, blockExt, "openai", "/v1/chat/completions", leakBody)
	if fail != nil || reply == nil || reply.Status != http.StatusForbidden {
		t.Fatalf("expected 403 block, got reply=%+v fail=%v", reply, fail)
	}
	if strings.Contains(string(reply.Body), secretValue) || strings.Contains(string(reply.Body), "SuperSecretPass99") {
		t.Fatalf("error body echoed secret value: %s", reply.Body)
	}
	if !strings.Contains(string(reply.Body), "github_token") {
		t.Fatalf("expected github_token finding in body: %s", reply.Body)
	}

	// Redact mode masks values in place and preserves valid JSON.
	redactExt, _ := buildTestExt(t, builtin.Activation{
		Name:   "secrets",
		Params: map[string]any{"action": "redact"},
	}, builtin.Options{})
	reply, st, fail := runRequestBody(t, redactExt, "openai", "/v1/chat/completions", leakBody)
	if fail != nil || reply != nil || !st.BodyChanged {
		t.Fatalf("redact mode failed: reply=%+v changed=%v fail=%v", reply, st.BodyChanged, fail)
	}
	if !json.Valid(st.Body) {
		t.Fatalf("redacted body is invalid JSON: %s", st.Body)
	}
	if strings.Contains(string(st.Body), secretValue) || strings.Contains(string(st.Body), "SuperSecretPass99") {
		t.Fatalf("redacted body still contains secret: %s", st.Body)
	}
	if !strings.Contains(string(st.Body), "[REDACTED:github_token]") {
		t.Fatalf("expected redaction marker in %s", st.Body)
	}

	// Allowlist permits matching secrets.
	allowExt, _ := buildTestExt(t, builtin.Activation{
		Name:   "secrets",
		Params: map[string]any{"allow": []string{`ghp_1234567890.*`}},
	}, builtin.Options{})
	onlyGH, _ := json.Marshal(map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": secretValue}},
	})
	if reply, _, fail := runRequestBody(t, allowExt, "openai", "/v1/chat/completions", onlyGH); fail != nil || reply != nil {
		t.Fatalf("allowlisted token was blocked: reply=%+v fail=%v", reply, fail)
	}
}

func TestMockSequenceSSEAndFixtures(t *testing.T) {
	// Sequence 429 -> 500 -> 200 (SSE).
	ext, _ := buildTestExt(t, builtin.Activation{
		Name: "mock",
		Params: map[string]any{
			"sequence":    []string{"429", "500", "200"},
			"retry_after": "2",
			"text":        "Hello mock world!",
			"chunk_size":  6,
		},
	}, builtin.Options{})

	reqBody := []byte(`{"model":"claude-sonnet-4-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	r1, _, f1 := runRequestBody(t, ext, "anthropic", "/v1/messages", reqBody)
	if f1 != nil || r1 == nil || r1.Status != http.StatusTooManyRequests || r1.Header.Get("Retry-After") != "2" {
		t.Fatalf("turn 1 = %+v, %v", r1, f1)
	}
	r2, _, f2 := runRequestBody(t, ext, "anthropic", "/v1/messages", reqBody)
	if f2 != nil || r2 == nil || r2.Status != http.StatusInternalServerError {
		t.Fatalf("turn 2 = %+v, %v", r2, f2)
	}
	r3, _, f3 := runRequestBody(t, ext, "anthropic", "/v1/messages", reqBody)
	if f3 != nil || r3 == nil || r3.Status != http.StatusOK {
		t.Fatalf("turn 3 = %+v, %v", r3, f3)
	}
	if !strings.Contains(r3.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected SSE Content-Type, got %q", r3.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(r3.Body), "event: content_block_delta") || !strings.Contains(string(r3.Body), "Hello ") || !strings.Contains(string(r3.Body), "event: message_stop") {
		t.Fatalf("unexpected Anthropic SSE body:\n%s", r3.Body)
	}

	// Deterministic fixtures file.
	dir := t.TempDir()
	fixPath := filepath.Join(dir, "fixtures.json")
	fixJSON := `{"fixtures":[
		{"name":"match-429","match":{"prompt_contains":"rate limit"},"response":{"status":429,"headers":{"Retry-After":"5"}}},
		{"name":"match-ok","match":{"route":"openai","prompt_contains":"ping"},"response":{"status":200,"text":"PONG","stream":false}}
	]}`
	if err := os.WriteFile(fixPath, []byte(fixJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	fixExt, _ := buildTestExt(t, builtin.Activation{
		Name:   "mock",
		Params: map[string]any{"fixtures": fixPath, "passthrough_unmatched": true},
	}, builtin.Options{})

	rlReq := []byte(`{"model":"gpt-5","messages":[{"role":"user","content":"please trigger rate limit"}]}`)
	rlReply, _, _ := runRequestBody(t, fixExt, "openai", "/v1/chat/completions", rlReq)
	if rlReply == nil || rlReply.Status != 429 || rlReply.Header.Get("X-Parallax-Mock-Fixture") != "match-429" {
		t.Fatalf("fixture 429 = %+v", rlReply)
	}
	okReq := []byte(`{"model":"gpt-5","messages":[{"role":"user","content":"ping"}]}`)
	okReply, _, _ := runRequestBody(t, fixExt, "openai", "/v1/chat/completions", okReq)
	if okReply == nil || okReply.Status != 200 || !strings.Contains(string(okReply.Body), `"PONG"`) {
		t.Fatalf("fixture ok = %+v", okReply)
	}
	unmatchedReq := []byte(`{"model":"gpt-5","messages":[{"role":"user","content":"other"}]}`)
	unmatchedReply, _, _ := runRequestBody(t, fixExt, "openai", "/v1/chat/completions", unmatchedReq)
	if unmatchedReply != nil {
		t.Fatalf("expected passthrough for unmatched fixture, got %+v", unmatchedReply)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestExperimentVariantsMetricsAndExternalEval(t *testing.T) {
	var evalMu sync.Mutex
	var evalPayloads []map[string]any
	evalClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var p map[string]any
			_ = json.NewDecoder(r.Body).Decode(&p)
			evalMu.Lock()
			evalPayloads = append(evalPayloads, p)
			evalMu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"score":0.95,"label":"pass"}`)),
			}, nil
		}),
	}

	dir := t.TempDir()
	variantsPath := filepath.Join(dir, "variants.json")
	variantsJSON := `{"name":"prompt-ab","strategy":"round_robin","variants":[
		{"name":"concise","model":"gpt-5-mini","system_append":"Be concise.","params":{"temperature":0.1}},
		{"name":"detailed","model":"gpt-5","system_append":"Be thorough.","params":{"temperature":0.7}}
	]}`
	if err := os.WriteFile(variantsPath, []byte(variantsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	resultsPath := filepath.Join(dir, "results.jsonl")

	ext, closer := buildTestExt(t, builtin.Activation{
		Name: "experiment",
		Params: map[string]any{
			"variants_file": variantsPath,
			"results_file":  resultsPath,
			"capture_text":  true,
			"eval_url":      "http://eval.local/score",
		},
	}, builtin.Options{HTTPClient: evalClient})

	plan, err := extension.NewPlan([]*extension.Extension{ext}, extension.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	parts := plan.Select("openai", http.MethodPost, "/v1/chat/completions")

	for i, wantModel := range []string{"gpt-5-mini", "gpt-5"} {
		x := plan.Begin("openai", parts)
		reqBody := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"Explain Go maps"}]}`)
		reqSt := &extension.RequestState{
			Method:  http.MethodPost,
			Path:    "/v1/chat/completions",
			Header:  http.Header{"Content-Type": {"application/json"}},
			Body:    reqBody,
			HasBody: true,
		}
		if _, fail := x.Request(context.Background(), extension.OnRequest, reqSt); fail != nil {
			t.Fatal(fail)
		}
		if _, fail := x.Request(context.Background(), extension.OnRequestBody, reqSt); fail != nil {
			t.Fatal(fail)
		}
		if !reqSt.BodyChanged || !strings.Contains(string(reqSt.Body), wantModel) {
			t.Fatalf("run %d: expected model %s in %s", i, wantModel, reqSt.Body)
		}
		respSt := &extension.ResponseState{
			Status:  http.StatusOK,
			Header:  http.Header{"Content-Type": {"application/json"}},
			Body:    []byte(`{"choices":[{"message":{"content":"Maps are hash tables."}}],"usage":{"prompt_tokens":12,"completion_tokens":8}}`),
			HasBody: true,
		}
		if _, fail := x.Response(context.Background(), extension.OnResponse, respSt); fail != nil {
			t.Fatal(fail)
		}
		if respSt.Header.Get("X-Parallax-Experiment") != "prompt-ab" {
			t.Fatalf("missing experiment header: %+v", respSt.Header)
		}
		if _, fail := x.Response(context.Background(), extension.OnResponseBody, respSt); fail != nil {
			t.Fatal(fail)
		}
		x.Finish(extension.Outcome{Status: 200, Origin: "upstream", Reason: "complete"})
	}

	if err := closer(); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(resultsPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSONL records, got %d:\n%s", len(lines), raw)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["input_tokens"] != float64(12) || rec["output_tokens"] != float64(8) {
		t.Fatalf("unexpected token counts: %+v", rec)
	}
	ev, _ := rec["eval"].(map[string]any)
	if ev["score"] != float64(0.95) || ev["label"] != "pass" {
		t.Fatalf("expected external eval result, got eval=%+v eval_error=%v full=%+v", rec["eval"], rec["eval_error"], rec)
	}
	evalMu.Lock()
	gotEvals := len(evalPayloads)
	evalMu.Unlock()
	if gotEvals != 2 {
		t.Fatalf("expected 2 external eval calls, got %d", gotEvals)
	}
}

func TestPruneDedupeAndLogTruncation(t *testing.T) {
	ext, _ := buildTestExt(t, builtin.Activation{
		Name: "prune",
		Params: map[string]any{
			"max_tool_chars":   200,
			"min_dedupe_chars": 50,
			"keep_recent":      2,
		},
	}, builtin.Options{})

	repeatedFile := strings.Repeat("package main\nfunc helper() {}\n", 6)
	var distinctLines strings.Builder
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&distinctLines, "line %02d: verbose compiler output detail\n", i)
	}
	noisyLog := "\x1b[32mSTART LOG\x1b[0m\n" +
		strings.Repeat("compiling step...\n", 10) +
		distinctLines.String() +
		"FINAL ERROR: exit status 1"

	payload, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5",
		"messages": []any{
			// Old turn 0: first read of file (should be deduped because turn 3 reads it again)
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": repeatedFile},
			}},
			// Old turn 1: huge noisy tool log (should strip ANSI, collapse repeats, truncate head+tail)
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "t2", "content": noisyLog},
			}},
			// Recent turn 2
			map[string]any{"role": "assistant", "content": "Checking again."},
			// Recent turn 3: newest copy of file (must be preserved intact!)
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "t3", "content": repeatedFile},
			}},
		},
	})

	reply, st, fail := runRequestBody(t, ext, "anthropic", "/v1/messages", payload)
	if fail != nil || reply != nil || !st.BodyChanged {
		t.Fatalf("prune failed: reply=%+v changed=%v fail=%v", reply, st.BodyChanged, fail)
	}
	var out struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(st.Body, &out); err != nil {
		t.Fatalf("pruned JSON invalid: %v", err)
	}
	// Turn 0 should be replaced with duplicate reference, preserving tool_result structure.
	if !strings.Contains(string(out.Messages[0].Content), "duplicate content omitted") || !strings.Contains(string(out.Messages[0].Content), `"tool_use_id":"t1"`) {
		t.Fatalf("turn 0 was not deduped cleanly: %s", out.Messages[0].Content)
	}
	// Turn 1 should have ANSI stripped, truncated, and keep head + tail error.
	t1 := string(out.Messages[1].Content)
	if strings.Contains(t1, `\u001b[`) || !strings.Contains(t1, "START LOG") || !strings.Contains(t1, "FINAL ERROR: exit status 1") || !strings.Contains(t1, "truncated") {
		t.Fatalf("turn 1 log truncation mismatch: %s", t1)
	}
	// Turn 3 (newest copy) must stay intact.
	if strings.Contains(string(out.Messages[3].Content), "duplicate content omitted") || !strings.Contains(string(out.Messages[3].Content), "func helper()") {
		t.Fatalf("newest copy in turn 3 was unexpectedly altered: %s", out.Messages[3].Content)
	}
}
