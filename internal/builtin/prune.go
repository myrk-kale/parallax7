package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/myrk-kale/parallax7/internal/extension"
)

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

func init() {
	register(Spec{
		Name:            "prune",
		Summary:         "Deduplicate repeated history blocks, collapse noisy logs, truncate oversized outputs, and trim prompts.",
		DefaultPriority: -75,
		Params: []ParamSpec{
			{Name: "dedupe", Type: ParamBool, Default: true, Description: "Replace older duplicate blocks with a short reference, keeping the newest copy."},
			{Name: "min_dedupe_chars", Type: ParamInt, Default: 120, Description: "Minimum characters for a block to be eligible for deduplication."},
			{Name: "max_tool_chars", Type: ParamInt, Default: 8000, Description: "Maximum characters kept per tool output/log block."},
			{Name: "max_message_chars", Type: ParamInt, Default: 24000, Description: "Maximum characters kept per non-tool message block."},
			{Name: "head_ratio", Type: ParamFloat, Default: 0.35, Description: "Fraction kept at the start when truncating (rest kept at the tail)."},
			{Name: "keep_recent", Type: ParamInt, Default: 4, Description: "Number of most recent conversation items kept protected from normal pruning."},
			{Name: "collapse_repeats", Type: ParamBool, Default: true, Description: "Collapse consecutive identical log lines."},
			{Name: "strip_ansi", Type: ParamBool, Default: true, Description: "Strip ANSI terminal escape sequences."},
			{Name: "collapse_whitespace", Type: ParamBool, Default: true, Description: "Collapse runs of 3+ blank lines and trailing spaces."},
		},
		build: buildPrune,
	})
}

type pruner struct {
	id                 string
	dedupe             bool
	minDedupeChars     int
	maxToolChars       int
	maxMessageChars    int
	headRatio          float64
	keepRecent         int
	collapseRepeats    bool
	stripANSI          bool
	collapseWhitespace bool
	logf               func(string, ...any)
}

type pruneStats struct {
	deduped   int
	truncated int
	cleaned   int
}

func buildPrune(id string, params map[string]any, opts Options) (*extension.Extension, func() error, error) {
	headRatio := paramFloat(params, "head_ratio", 0.35)
	if headRatio <= 0 || headRatio >= 1 {
		return nil, nil, fmt.Errorf("head_ratio must be between 0 and 1")
	}
	maxTool := paramInt(params, "max_tool_chars", 8000)
	if maxTool < 0 {
		return nil, nil, fmt.Errorf("max_tool_chars must not be negative")
	}
	maxMsg := paramInt(params, "max_message_chars", 24000)
	if maxMsg < 0 {
		return nil, nil, fmt.Errorf("max_message_chars must not be negative")
	}
	keepRecent := paramInt(params, "keep_recent", 4)
	if keepRecent < 0 {
		return nil, nil, fmt.Errorf("keep_recent must not be negative")
	}
	minDedupe := paramInt(params, "min_dedupe_chars", 120)
	if minDedupe < 1 {
		minDedupe = 1
	}

	p := &pruner{
		id:                 id,
		dedupe:             paramBool(params, "dedupe", true),
		minDedupeChars:     minDedupe,
		maxToolChars:       maxTool,
		maxMessageChars:    maxMsg,
		headRatio:          headRatio,
		keepRecent:         keepRecent,
		collapseRepeats:    paramBool(params, "collapse_repeats", true),
		stripANSI:          paramBool(params, "strip_ansi", true),
		collapseWhitespace: paramBool(params, "collapse_whitespace", true),
		logf:               opts.Logf,
	}

	ext := &extension.Extension{
		Hooks: map[extension.Hook]bool{extension.OnRequestBody: true},
		Permissions: map[extension.Permission]bool{
			extension.RequestBodyRead:  true,
			extension.RequestBodyWrite: true,
		},
		Runner: extension.RunnerFunc(p.run),
	}
	return ext, nil, nil
}

type textRef struct {
	turnIdx int
	isTool  bool
	get     func() string
	set     func(string)
}

func (p *pruner) run(_ context.Context, hook extension.Hook, in *extension.Input) (*extension.Result, error) {
	if hook != extension.OnRequestBody || in.Request == nil || in.Request.Body == nil {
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
	refs, totalTurns := collectConversationRefs(proto, body)
	if len(refs) == 0 {
		return nil, nil
	}

	var st pruneStats
	changed := false
	recentCutoff := totalTurns - p.keepRecent
	if recentCutoff < 0 {
		recentCutoff = 0
	}

	// Pass 1: clean ANSI, consecutive duplicate log lines, and excessive blank lines.
	for _, ref := range refs {
		orig := ref.get()
		cleaned := p.cleanText(orig)
		if cleaned != orig {
			ref.set(cleaned)
			st.cleaned++
			changed = true
		}
	}

	// Pass 2: deduplicate identical blocks from newest to oldest so the latest
	// version (e.g. a freshly re-read file) is always preserved.
	if p.dedupe {
		seen := map[string]bool{}
		for i := len(refs) - 1; i >= 0; i-- {
			ref := refs[i]
			txt := ref.get()
			if utf8.RuneCountInString(txt) < p.minDedupeChars {
				continue
			}
			fp := fingerprintText(txt)
			if seen[fp] {
				if ref.turnIdx < recentCutoff || ref.isTool {
					ref.set(fmt.Sprintf("[duplicate content omitted: repeated in later turn, %d chars]", utf8.RuneCountInString(txt)))
					st.deduped++
					changed = true
				}
				continue
			}
			seen[fp] = true
		}
	}

	// Pass 3: truncate oversized tool outputs and older messages using head+tail.
	for _, ref := range refs {
		txt := ref.get()
		limit := p.maxMessageChars
		if ref.isTool {
			limit = p.maxToolChars
		}
		if limit <= 0 {
			continue
		}
		// Recent turns keep normal messages untouched; runaway tool logs above 2x
		// max_tool_chars are still capped so a single massive log cannot blow up context.
		if ref.turnIdx >= recentCutoff {
			if !ref.isTool || utf8.RuneCountInString(txt) <= limit*2 {
				continue
			}
		}
		if utf8.RuneCountInString(txt) > limit {
			ref.set(truncateHeadTail(txt, limit, p.headRatio))
			st.truncated++
			changed = true
		}
	}

	if !changed {
		return nil, nil
	}
	updated, err := marshalJSON(body)
	if err != nil {
		return nil, err
	}
	if p.logf != nil && len(raw) > 0 {
		savedPct := float64(len(raw)-len(updated)) * 100 / float64(len(raw))
		p.logf("extension %q: route=%s before_bytes=%d after_bytes=%d saved_pct=%s deduped=%d truncated=%d cleaned=%d",
			p.id, in.Route, len(raw), len(updated), fmtFloat(savedPct), st.deduped, st.truncated, st.cleaned)
	}
	return &extension.Result{
		Op:   extension.OpReplace,
		Body: extension.NewBody(updated),
	}, nil
}

func (p *pruner) cleanText(s string) string {
	out := s
	if p.stripANSI && strings.Contains(out, "\x1b[") {
		out = ansiEscapeRe.ReplaceAllString(out, "")
	}
	if p.collapseRepeats && strings.Contains(out, "\n") {
		out = collapseConsecutiveLines(out)
	}
	if p.collapseWhitespace {
		out = collapseExcessBlankLines(out)
	}
	return out
}

func collapseConsecutiveLines(s string) string {
	lines := strings.Split(s, "\n")
	if len(lines) < 4 {
		return s
	}
	var out []string
	changed := false
	for i := 0; i < len(lines); {
		j := i + 1
		for j < len(lines) && lines[j] == lines[i] {
			j++
		}
		run := j - i
		if run >= 4 && strings.TrimSpace(lines[i]) != "" {
			out = append(out, lines[i], fmt.Sprintf("... [repeated %d more times]", run-1))
			changed = true
		} else {
			out = append(out, lines[i:j]...)
		}
		i = j
	}
	if !changed {
		return s
	}
	return strings.Join(out, "\n")
}

func collapseExcessBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	blanks := 0
	changed := false
	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t\r")
		if trimmed != line {
			changed = true
		}
		if trimmed == "" {
			blanks++
			if blanks <= 2 {
				out = append(out, "")
			} else {
				changed = true
			}
			continue
		}
		blanks = 0
		out = append(out, trimmed)
	}
	if !changed {
		return s
	}
	return strings.Join(out, "\n")
}

func truncateHeadTail(s string, maxChars int, headRatio float64) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	const markerReserve = 64
	budget := maxChars - markerReserve
	if budget < 32 {
		budget = maxChars
	}
	headLen := int(float64(budget) * headRatio)
	if headLen < 16 {
		headLen = budget / 2
	}
	tailLen := budget - headLen
	if tailLen < 16 {
		tailLen = 16
		headLen = budget - tailLen
	}
	if headLen <= 0 || headLen+tailLen >= len(runes) {
		return string(runes[:maxChars])
	}
	omitted := len(runes) - headLen - tailLen
	marker := fmt.Sprintf("\n... [truncated %d chars by parallax7 prune] ...\n", omitted)
	return string(runes[:headLen]) + marker + string(runes[len(runes)-tailLen:])
}

func fingerprintText(s string) string {
	norm := strings.Join(strings.Fields(s), " ")
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:16])
}

func collectConversationRefs(proto protocolKind, body map[string]any) ([]textRef, int) {
	var refs []textRef
	switch proto {
	case protoAnthropic:
		msgs, ok := body["messages"].([]any)
		if !ok {
			return nil, 0
		}
		for idx, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			appendAnthropicContentRefs(m, idx, false, &refs)
		}
		return refs, len(msgs)

	case protoResponses:
		items, ok := body["input"].([]any)
		if !ok {
			return nil, 0
		}
		for idx, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			isTool := typ == "function_call_output" || typ == "tool_result" || typ == "custom_tool_call_output"
			if _, ok := m["output"].(string); ok {
				mm := m
				refs = append(refs, textRef{
					turnIdx: idx,
					isTool:  true,
					get:     func() string { s, _ := mm["output"].(string); return s },
					set:     func(v string) { mm["output"] = v },
				})
				continue
			}
			appendGenericContentRefs(m, idx, isTool, &refs)
		}
		return refs, len(items)

	case protoGemini:
		target := body
		if inner, ok := body["request"].(map[string]any); ok {
			target = inner
		}
		contents, ok := target["contents"].([]any)
		if !ok {
			return nil, 0
		}
		for idx, item := range contents {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			parts, ok := m["parts"].([]any)
			if !ok {
				continue
			}
			for _, pItem := range parts {
				pm, ok := pItem.(map[string]any)
				if !ok {
					continue
				}
				if _, ok := pm["text"].(string); ok {
					pp := pm
					refs = append(refs, textRef{
						turnIdx: idx,
						isTool:  false,
						get:     func() string { s, _ := pp["text"].(string); return s },
						set:     func(v string) { pp["text"] = v },
					})
				}
				if fr, ok := pm["functionResponse"].(map[string]any); ok {
					if resp, ok := fr["response"].(map[string]any); ok {
						for k, v := range resp {
							if _, isStr := v.(string); isStr {
								rr, key := resp, k
								refs = append(refs, textRef{
									turnIdx: idx,
									isTool:  true,
									get:     func() string { s, _ := rr[key].(string); return s },
									set:     func(nv string) { rr[key] = nv },
								})
							}
						}
					}
				}
			}
		}
		return refs, len(contents)

	default: // OpenAI Chat Completions
		msgs, ok := body["messages"].([]any)
		if !ok {
			return nil, 0
		}
		for idx, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			if role == "system" || role == "developer" {
				continue
			}
			isTool := role == "tool" || role == "function"
			appendGenericContentRefs(m, idx, isTool, &refs)
		}
		return refs, len(msgs)
	}
}

func appendAnthropicContentRefs(m map[string]any, idx int, isTool bool, refs *[]textRef) {
	switch c := m["content"].(type) {
	case string:
		mm := m
		*refs = append(*refs, textRef{
			turnIdx: idx,
			isTool:  isTool,
			get:     func() string { s, _ := mm["content"].(string); return s },
			set:     func(v string) { mm["content"] = v },
		})
	case []any:
		for _, block := range c {
			bm, ok := block.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := bm["type"].(string)
			switch typ {
			case "text":
				if _, ok := bm["text"].(string); ok {
					bb := bm
					*refs = append(*refs, textRef{
						turnIdx: idx,
						isTool:  isTool,
						get:     func() string { s, _ := bb["text"].(string); return s },
						set:     func(v string) { bb["text"] = v },
					})
				}
			case "tool_result":
				appendAnthropicContentRefs(bm, idx, true, refs)
			}
		}
	}
}

func appendGenericContentRefs(m map[string]any, idx int, isTool bool, refs *[]textRef) {
	switch c := m["content"].(type) {
	case string:
		mm := m
		*refs = append(*refs, textRef{
			turnIdx: idx,
			isTool:  isTool,
			get:     func() string { s, _ := mm["content"].(string); return s },
			set:     func(v string) { mm["content"] = v },
		})
	case []any:
		for _, block := range c {
			bm, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if _, ok := bm["text"].(string); ok {
				bb := bm
				*refs = append(*refs, textRef{
					turnIdx: idx,
					isTool:  isTool,
					get:     func() string { s, _ := bb["text"].(string); return s },
					set:     func(v string) { bb["text"] = v },
				})
			}
		}
	}
}
