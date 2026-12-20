package builtin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/myrk-kale/parallax7/internal/extension"
)

const maxCapturedTextBytes = 32 * 1024

func init() {
	register(Spec{
		Name:            "experiment",
		Summary:         "Run A/B variants of system prompts, instructions, or model settings and log latency, tokens, and external evaluations.",
		DefaultPriority: -25,
		Params: []ParamSpec{
			{Name: "name", Type: ParamString, Default: "default", Description: "Experiment name recorded in headers and results."},
			{Name: "variants_file", Type: ParamString, Default: "", Description: "Path to a JSON file defining experiment variants."},
			{Name: "models", Type: ParamStrings, Default: []string{}, Description: "Quick shorthand: comma-separated model names to test as variants."},
			{Name: "system_variants", Type: ParamStrings, Default: []string{}, Description: "Quick shorthand: list of system prompt suffixes to test as variants."},
			{Name: "strategy", Type: ParamString, Default: "round_robin", Description: "Assignment strategy: 'round_robin', 'hash', or 'weighted'."},
			{Name: "header", Type: ParamString, Default: "X-Parallax-Variant", Description: "Request header that pins a specific variant by name."},
			{Name: "seed", Type: ParamInt, Default: 1, Description: "Deterministic seed for weighted variant assignment."},
			{Name: "results_file", Type: ParamString, Default: "", Description: "JSONL file for experiment metrics (default <cache>/parallax7/experiments.jsonl, '-' for log only)."},
			{Name: "capture_text", Type: ParamBool, Default: false, Description: "Include truncated prompt and response text in results and evaluator payloads."},
			{Name: "eval_url", Type: ParamString, Default: "", Description: "Optional HTTP endpoint called asynchronously with run data for external quality scoring."},
			{Name: "eval_timeout_ms", Type: ParamInt, Default: 5000, Description: "Timeout in milliseconds for external evaluator requests."},
		},
		build: buildExperiment,
	})
}

type experimentVariant struct {
	Name          string         `json:"name"`
	Weight        float64        `json:"weight,omitempty"`
	Model         string         `json:"model,omitempty"`
	System        string         `json:"system,omitempty"`
	SystemPrepend string         `json:"system_prepend,omitempty"`
	SystemAppend  string         `json:"system_append,omitempty"`
	Params        map[string]any `json:"params,omitempty"`
}

type variantsDoc struct {
	Name     string              `json:"name,omitempty"`
	Strategy string              `json:"strategy,omitempty"`
	Variants []experimentVariant `json:"variants"`
}

type experimentRun struct {
	runID           string
	experiment      string
	variant         string
	route           string
	proto           protocolKind
	origModel       string
	effectiveModel  string
	startedAt       time.Time
	ttftMs          int64
	hasFirstToken   bool
	estInputTokens  int
	inputTokens     int
	outputTokens    int
	promptHash      string
	promptText      string
	responseBuilder strings.Builder
	pinnedVariant   string
}

type experimentRecord struct {
	Timestamp       string         `json:"timestamp"`
	RunID           string         `json:"run_id"`
	Experiment      string         `json:"experiment"`
	Variant         string         `json:"variant"`
	Route           string         `json:"route"`
	OriginalModel   string         `json:"original_model,omitempty"`
	Model           string         `json:"model,omitempty"`
	Status          int            `json:"status"`
	Outcome         string         `json:"outcome"`
	DurationMs      int64          `json:"duration_ms"`
	TTFTMs          int64          `json:"ttft_ms,omitempty"`
	EstimatedInTok  int            `json:"estimated_input_tokens,omitempty"`
	InputTokens     int            `json:"input_tokens,omitempty"`
	OutputTokens    int            `json:"output_tokens,omitempty"`
	TotalTokens     int            `json:"total_tokens,omitempty"`
	PromptHash      string         `json:"prompt_hash,omitempty"`
	PromptPreview   string         `json:"prompt_preview,omitempty"`
	ResponsePreview string         `json:"response_preview,omitempty"`
	Eval            map[string]any `json:"eval,omitempty"`
	EvalError       string         `json:"eval_error,omitempty"`
}

type experimentRunner struct {
	id          string
	name        string
	variants    []experimentVariant
	byName      map[string]experimentVariant
	strategy    string
	headerName  string
	captureText bool
	evalURL     string
	evalClient  *http.Client
	logf        func(string, ...any)

	mu     sync.Mutex
	rrIdx  int
	rng    *rand.Rand
	active map[string]*experimentRun

	fileMu sync.Mutex
	file   *os.File

	evalWG sync.WaitGroup
}

func buildExperiment(id string, params map[string]any, opts Options) (*extension.Extension, func() error, error) {
	expName := paramString(params, "name", "default")
	strategy := strings.ToLower(strings.TrimSpace(paramString(params, "strategy", "round_robin")))
	headerName := paramString(params, "header", "X-Parallax-Variant")
	seed := paramInt(params, "seed", 1)
	captureText := paramBool(params, "capture_text", false)
	evalURL := strings.TrimSpace(paramString(params, "eval_url", ""))
	evalTimeoutMs := paramInt(params, "eval_timeout_ms", 5000)
	if evalTimeoutMs <= 0 {
		return nil, nil, fmt.Errorf("eval_timeout_ms must be positive")
	}

	var variants []experimentVariant
	if vf := paramString(params, "variants_file", ""); vf != "" {
		if !filepath.IsAbs(vf) && opts.BaseDir != "" {
			vf = filepath.Join(opts.BaseDir, vf)
		}
		doc, err := loadVariantsFile(vf)
		if err != nil {
			return nil, nil, err
		}
		if doc.Name != "" && expName == "default" {
			expName = doc.Name
		}
		if doc.Strategy != "" && params["strategy"] == nil {
			strategy = strings.ToLower(strings.TrimSpace(doc.Strategy))
		}
		variants = doc.Variants
	}
	if models := paramStrings(params, "models"); len(models) > 0 {
		variants = nil
		for _, m := range models {
			variants = append(variants, experimentVariant{Name: m, Model: m, Weight: 1})
		}
	}
	if sysVars := paramStrings(params, "system_variants"); len(sysVars) > 0 {
		if len(variants) == 0 {
			for i, sv := range sysVars {
				variants = append(variants, experimentVariant{
					Name:         fmt.Sprintf("v%d", i+1),
					SystemAppend: sv,
					Weight:       1,
				})
			}
		} else {
			// Combine existing variants with system variants pairwise when equal length.
			for i := 0; i < len(variants) && i < len(sysVars); i++ {
				variants[i].SystemAppend = sysVars[i]
			}
		}
	}
	if len(variants) == 0 {
		variants = []experimentVariant{{Name: "control", Weight: 1}}
	}

	if strategy != "round_robin" && strategy != "hash" && strategy != "weighted" {
		return nil, nil, fmt.Errorf("strategy must be 'round_robin', 'hash', or 'weighted', got %q", strategy)
	}

	byName := make(map[string]experimentVariant, len(variants))
	for i := range variants {
		if variants[i].Name == "" {
			variants[i].Name = fmt.Sprintf("v%d", i+1)
		}
		if variants[i].Weight <= 0 {
			variants[i].Weight = 1
		}
		byName[variants[i].Name] = variants[i]
	}

	resultsPath := strings.TrimSpace(paramString(params, "results_file", ""))
	if resultsPath == "" {
		if dir, err := os.UserCacheDir(); err == nil {
			resultsPath = filepath.Join(dir, "parallax7", "experiments.jsonl")
		} else {
			resultsPath = "-"
		}
	} else if resultsPath != "-" && !filepath.IsAbs(resultsPath) && opts.BaseDir != "" {
		resultsPath = filepath.Join(opts.BaseDir, resultsPath)
	}

	var resultsFile *os.File
	if resultsPath != "-" {
		if err := os.MkdirAll(filepath.Dir(resultsPath), 0o755); err != nil {
			return nil, nil, fmt.Errorf("create results dir: %w", err)
		}
		f, err := os.OpenFile(resultsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, nil, fmt.Errorf("open results_file: %w", err)
		}
		resultsFile = f
	}

	evalClient := opts.HTTPClient
	if evalClient == nil {
		evalClient = &http.Client{Timeout: time.Duration(evalTimeoutMs) * time.Millisecond}
	}
	er := &experimentRunner{
		id:          id,
		name:        expName,
		variants:    variants,
		byName:      byName,
		strategy:    strategy,
		headerName:  headerName,
		captureText: captureText || evalURL != "",
		evalURL:     evalURL,
		evalClient:  evalClient,
		logf:        opts.Logf,
		rng:         rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x517cc1b727220a95)),
		active:      map[string]*experimentRun{},
		file:        resultsFile,
	}

	ext := &extension.Extension{
		Hooks: map[extension.Hook]bool{
			extension.OnRequest:      true,
			extension.OnRequestBody:  true,
			extension.OnResponse:     true,
			extension.OnResponseBody: true,
			extension.OnMessage:      true,
			extension.OnComplete:     true,
			extension.OnClose:        true,
		},
		Framings: map[extension.Framing]bool{
			extension.SSE:    true,
			extension.NDJSON: true,
		},
		Permissions: map[extension.Permission]bool{
			extension.RequestBodyRead:      true,
			extension.RequestBodyWrite:     true,
			extension.ResponseHeadersWrite: true,
			extension.ResponseBodyRead:     true,
			extension.ResponseMessagesRead: true,
		},
		Runner: extension.RunnerFunc(er.run),
	}
	return ext, er.close, nil
}

func loadVariantsFile(path string) (*variantsDoc, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read variants_file: %w", err)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var list []experimentVariant
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("parse variants array: %w", err)
		}
		return &variantsDoc{Variants: list}, nil
	}
	var doc variantsDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, fmt.Errorf("parse variants_file: %w", err)
	}
	return &doc, nil
}

func (e *experimentRunner) close() error {
	done := make(chan struct{})
	go func() {
		e.evalWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	e.fileMu.Lock()
	defer e.fileMu.Unlock()
	if e.file != nil {
		err := e.file.Close()
		e.file = nil
		return err
	}
	return nil
}

func (e *experimentRunner) run(_ context.Context, hook extension.Hook, in *extension.Input) (*extension.Result, error) {
	switch hook {
	case extension.OnRequest:
		if in.Request == nil || e.headerName == "" {
			return nil, nil
		}
		if pinned := strings.TrimSpace(in.Request.Headers.Get(e.headerName)); pinned != "" {
			e.mu.Lock()
			e.active[in.ID] = &experimentRun{runID: in.ID, pinnedVariant: pinned, startedAt: time.Now()}
			e.mu.Unlock()
		}
		return nil, nil

	case extension.OnRequestBody:
		return e.onRequestBody(in)

	case extension.OnResponse:
		e.mu.Lock()
		r := e.active[in.ID]
		e.mu.Unlock()
		if r == nil {
			return nil, nil
		}
		return &extension.Result{
			Op: extension.OpReplace,
			Headers: http.Header{
				"X-Parallax-Experiment": {r.experiment},
				"X-Parallax-Variant":    {r.variant},
				"X-Parallax-Run-Id":     {r.runID},
			},
		}, nil

	case extension.OnResponseBody:
		e.onResponseBody(in)
		return nil, nil

	case extension.OnMessage:
		e.onMessage(in)
		return nil, nil

	case extension.OnComplete, extension.OnClose:
		e.finish(in)
		return nil, nil
	}
	return nil, nil
}

func (e *experimentRunner) onRequestBody(in *extension.Input) (*extension.Result, error) {
	if in.Request == nil || in.Request.Body == nil {
		return nil, nil
	}
	raw, err := in.Request.Body.Bytes()
	if err != nil || len(raw) == 0 {
		return nil, nil
	}
	body, ok := decodeJSONMap(raw)
	if !ok {
		return nil, nil
	}
	proto := detectProtocol(in.Route, in.Request.Path, body)
	origModel := extractModel(body, in.Request.Path)
	prompt := extractPromptText(proto, body)
	sum := sha256.Sum256([]byte(prompt))
	promptHash := hex.EncodeToString(sum[:8])

	e.mu.Lock()
	existing := e.active[in.ID]
	pinned := ""
	if existing != nil {
		pinned = existing.pinnedVariant
	}
	variant := e.pickVariant(pinned, promptHash)
	run := &experimentRun{
		runID:          in.ID,
		experiment:     e.name,
		variant:        variant.Name,
		route:          in.Route,
		proto:          proto,
		origModel:      origModel,
		effectiveModel: origModel,
		startedAt:      time.Now(),
		estInputTokens: estimateTokens(raw, body, 4.0),
		promptHash:     promptHash,
	}
	if e.captureText {
		run.promptText = truncateUTF8(prompt, maxCapturedTextBytes)
	}
	e.active[in.ID] = run
	e.mu.Unlock()

	mutated := false
	if variant.Model != "" {
		body["model"] = variant.Model
		run.effectiveModel = variant.Model
		mutated = true
	}
	if applySystemMutation(proto, body, variant.System, variant.SystemPrepend, variant.SystemAppend) {
		mutated = true
	}
	for k, v := range variant.Params {
		body[k] = v
		mutated = true
	}
	if !mutated {
		return nil, nil
	}
	updated, err := marshalJSON(body)
	if err != nil {
		return nil, err
	}
	return &extension.Result{Op: extension.OpReplace, Body: extension.NewBody(updated)}, nil
}

func (e *experimentRunner) pickVariant(pinned, promptHash string) experimentVariant {
	if pinned != "" {
		if v, ok := e.byName[pinned]; ok {
			return v
		}
	}
	if len(e.variants) == 1 {
		return e.variants[0]
	}
	switch e.strategy {
	case "hash":
		var acc uint64
		for i := 0; i < len(promptHash); i++ {
			acc = acc*31 + uint64(promptHash[i])
		}
		return e.variants[int(acc%uint64(len(e.variants)))]
	case "weighted":
		total := 0.0
		for _, v := range e.variants {
			total += v.Weight
		}
		target := e.rng.Float64() * total
		acc := 0.0
		for _, v := range e.variants {
			acc += v.Weight
			if target <= acc {
				return v
			}
		}
		return e.variants[len(e.variants)-1]
	default: // round_robin
		v := e.variants[e.rrIdx%len(e.variants)]
		e.rrIdx++
		return v
	}
}

func (e *experimentRunner) onResponseBody(in *extension.Input) {
	if in.Response == nil || in.Response.Body == nil {
		return
	}
	e.mu.Lock()
	r := e.active[in.ID]
	e.mu.Unlock()
	if r == nil {
		return
	}
	raw, err := in.Response.Body.Bytes()
	if err != nil || len(raw) == 0 {
		return
	}
	payload, ok := decodeJSONMap(raw)
	if !ok {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if inTok, outTok, found := extractUsage(r.proto, payload); found {
		if inTok > 0 {
			r.inputTokens = inTok
		}
		if outTok > 0 {
			r.outputTokens = outTok
		}
	}
	if e.captureText {
		if txt := extractResponseText(r.proto, payload); txt != "" {
			r.responseBuilder.WriteString(truncateUTF8(txt, maxCapturedTextBytes))
		}
	}
}

func (e *experimentRunner) onMessage(in *extension.Input) {
	if in.Message == nil || in.Message.Direction != extension.Response || in.Message.Data == nil {
		return
	}
	raw, err := in.Message.Data.Bytes()
	if err != nil || len(raw) == 0 {
		return
	}
	e.mu.Lock()
	r := e.active[in.ID]
	if r == nil {
		e.mu.Unlock()
		return
	}
	if !r.hasFirstToken {
		r.hasFirstToken = true
		r.ttftMs = time.Since(r.startedAt).Milliseconds()
	}
	payload, ok := decodeJSONMap(raw)
	if ok {
		if inTok, outTok, found := extractUsage(r.proto, payload); found {
			if inTok > 0 {
				r.inputTokens = inTok
			}
			if outTok > 0 {
				r.outputTokens = outTok
			}
		}
		if e.captureText && r.responseBuilder.Len() < maxCapturedTextBytes {
			if delta := extractDeltaText(r.proto, payload); delta != "" {
				rem := maxCapturedTextBytes - r.responseBuilder.Len()
				r.responseBuilder.WriteString(truncateUTF8(delta, rem))
			}
		}
	}
	e.mu.Unlock()
}

func (e *experimentRunner) finish(in *extension.Input) {
	e.mu.Lock()
	r, ok := e.active[in.ID]
	if ok {
		delete(e.active, in.ID)
	}
	e.mu.Unlock()
	if !ok || r == nil || r.variant == "" {
		return
	}

	rec := experimentRecord{
		Timestamp:      time.Now().UTC().Format(time.RFC3339Nano),
		RunID:          r.runID,
		Experiment:     r.experiment,
		Variant:        r.variant,
		Route:          r.route,
		OriginalModel:  r.origModel,
		Model:          r.effectiveModel,
		TTFTMs:         r.ttftMs,
		EstimatedInTok: r.estInputTokens,
		InputTokens:    r.inputTokens,
		OutputTokens:   r.outputTokens,
		TotalTokens:    r.inputTokens + r.outputTokens,
		PromptHash:     r.promptHash,
	}
	if in.Outcome != nil {
		rec.Status = in.Outcome.Status
		rec.Outcome = in.Outcome.Reason
		rec.DurationMs = in.Outcome.DurationMs
	} else {
		rec.DurationMs = time.Since(r.startedAt).Milliseconds()
	}
	if e.captureText {
		rec.PromptPreview = r.promptText
		rec.ResponsePreview = r.responseBuilder.String()
	}

	if e.evalURL != "" {
		e.evalWG.Add(1)
		go func(record experimentRecord) {
			defer e.evalWG.Done()
			e.runExternalEval(&record)
			e.writeRecord(record)
		}(rec)
		return
	}
	e.writeRecord(rec)
}

func (e *experimentRunner) runExternalEval(rec *experimentRecord) {
	payload, err := marshalJSON(rec)
	if err != nil {
		rec.EvalError = err.Error()
		return
	}
	req, err := http.NewRequest(http.MethodPost, e.evalURL, bytes.NewReader(payload))
	if err != nil {
		rec.EvalError = err.Error()
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.evalClient.Do(req)
	if err != nil {
		rec.EvalError = err.Error()
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		rec.EvalError = err.Error()
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rec.EvalError = fmt.Sprintf("evaluator returned HTTP %d", resp.StatusCode)
		return
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		rec.EvalError = "invalid evaluator JSON"
		return
	}
	rec.Eval = parsed
}

func (e *experimentRunner) writeRecord(rec experimentRecord) {
	if e.logf != nil {
		e.logf("extension %q: experiment=%s variant=%s model=%s status=%d duration_ms=%d ttft_ms=%d in_tok=%d out_tok=%d",
			e.id, rec.Experiment, rec.Variant, rec.Model, rec.Status, rec.DurationMs, rec.TTFTMs, rec.InputTokens, rec.OutputTokens)
	}
	line, err := marshalJSON(rec)
	if err != nil {
		return
	}
	e.fileMu.Lock()
	defer e.fileMu.Unlock()
	if e.file != nil {
		_, _ = e.file.Write(append(line, '\n'))
	}
}
