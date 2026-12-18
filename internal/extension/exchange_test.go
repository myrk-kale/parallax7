package extension

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	r.calls = append(r.calls, s)
	r.mu.Unlock()
}

func ext(id string, fn func(Hook, *Input) (*Result, error), hooks []Hook, perms ...Permission) *Extension {
	e := &Extension{ID: id, Timeout: time.Second, Hooks: map[Hook]bool{}, Permissions: map[Permission]bool{}}
	for _, h := range hooks {
		e.Hooks[h] = true
	}
	for _, p := range perms {
		e.Permissions[p] = true
	}
	if e.Hooks[OnMessage] || e.Hooks[OnStreamEnd] {
		e.Framings = map[Framing]bool{SSE: true, NDJSON: true, WebSocket: true}
	}
	e.Runner = RunnerFunc(func(_ context.Context, h Hook, in *Input) (*Result, error) { return fn(h, in) })
	return e
}

func plan(t *testing.T, exts ...*Extension) *Plan {
	t.Helper()
	p, err := NewPlan(exts, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func begin(p *Plan) *Exchange { return p.Begin("openai", p.Select("openai", "POST", "/v1/responses")) }

func cont(Hook, *Input) (*Result, error) { return &Result{Op: OpContinue}, nil }

func text(s string) *Body { return &Body{Text: &s} }

func TestOrderAndComposition(t *testing.T) {
	rec := &recorder{}
	tagger := func(id string, prio int) *Extension {
		e := ext(id, func(h Hook, in *Input) (*Result, error) {
			rec.add(id + ":" + string(h))
			return &Result{Op: OpPatch, Patch: json.RawMessage(`[{"op":"add","path":"/tags/-","value":"` + id + `"}]`)}, nil
		}, []Hook{OnRequestBody, OnResponseBody}, RequestBodyRead, RequestBodyWrite, ResponseBodyRead, ResponseBodyWrite)
		e.Priority = prio
		return e
	}
	p := plan(t, tagger("c", 5), tagger("a", 1), tagger("b", 1))
	x := begin(p)
	req := &RequestState{Header: http.Header{}, Body: []byte(`{"tags":[]}`), HasBody: true}
	if reply, f := x.Request(context.Background(), OnRequestBody, req); reply != nil || f != nil {
		t.Fatal(reply, f)
	}
	if string(req.Body) != `{"tags":["a","b","c"]}` || !req.BodyChanged {
		t.Fatalf("request body = %s", req.Body)
	}
	res := &ResponseState{Status: 200, Header: http.Header{}, Body: []byte(`{"tags":[]}`), HasBody: true}
	if reply, f := x.Response(context.Background(), OnResponseBody, res); reply != nil || f != nil {
		t.Fatal(reply, f)
	}
	if string(res.Body) != `{"tags":["c","b","a"]}` {
		t.Fatalf("response body = %s", res.Body)
	}
	want := []string{"a:onRequestBody", "b:onRequestBody", "c:onRequestBody", "c:onResponseBody", "b:onResponseBody", "a:onResponseBody"}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Fatalf("calls = %v", rec.calls)
	}
}

func TestPatchIsAtomicAndFailurePolicies(t *testing.T) {
	bad := func(Hook, *Input) (*Result, error) {
		return &Result{Op: OpPatch, Patch: json.RawMessage(`[{"op":"add","path":"/x","value":1},{"op":"remove","path":"/missing"}]`)}, nil
	}
	for _, open := range []bool{true, false} {
		e := ext("bad", bad, []Hook{OnRequestBody}, RequestBodyRead, RequestBodyWrite)
		e.FailOpen = open
		x := begin(plan(t, e))
		st := &RequestState{Header: http.Header{}, Body: []byte(`{"a":1}`), HasBody: true}
		_, f := x.Request(context.Background(), OnRequestBody, st)
		if string(st.Body) != `{"a":1}` || st.BodyChanged {
			t.Fatalf("partial patch applied: %s", st.Body)
		}
		if open && f != nil {
			t.Fatalf("fail-open returned %v", f)
		}
		if !open && (f == nil || f.Status != http.StatusInternalServerError) {
			t.Fatalf("fail-closed returned %v", f)
		}
	}
}

func TestFailedOpenExtensionLeavesTheExchange(t *testing.T) {
	calls := 0
	e := ext("flaky", func(Hook, *Input) (*Result, error) {
		calls++
		return nil, errors.New("boom")
	}, []Hook{OnRequest, BeforeSend})
	e.FailOpen = true
	x := begin(plan(t, e))
	st := &RequestState{Header: http.Header{}}
	x.Request(context.Background(), OnRequest, st)
	x.Request(context.Background(), BeforeSend, st)
	if calls != 1 {
		t.Fatalf("failed extension called %d times", calls)
	}
}

func TestRespondRules(t *testing.T) {
	respond := func(status int) func(Hook, *Input) (*Result, error) {
		return func(Hook, *Input) (*Result, error) {
			return &Result{Op: OpRespond, Status: status, Headers: http.Header{"Retry-After": {"3"}}, Body: &Body{JSON: json.RawMessage(`{"error":"x"}`)}}, nil
		}
	}
	x := begin(plan(t, ext("deny", respond(429), []Hook{OnRequest}, Respond)))
	reply, f := x.Request(context.Background(), OnRequest, &RequestState{Header: http.Header{}})
	if f != nil || reply == nil || reply.Status != 429 || reply.Header.Get("Content-Type") != "application/json" || reply.Header.Get("Retry-After") != "3" {
		t.Fatalf("reply = %+v, failure = %v", reply, f)
	}

	cases := []struct {
		name  string
		exts  []*Extension
		valid bool
	}{
		{"success without permission", []*Extension{ext("cache", respond(200), []Hook{OnRequest}, Respond)}, false},
		{"success with permission", []*Extension{ext("cache", respond(200), []Hook{OnRequest}, Respond, RespondSuccess)}, true},
		{"redirect", []*Extension{ext("r", respond(302), []Hook{OnRequest}, Respond, RespondSuccess)}, false},
		{"success while a required extension reads the response", []*Extension{
			ext("cache", respond(200), []Hook{BeforeSend}, Respond, RespondSuccess),
			func() *Extension {
				e := ext("audit", cont, []Hook{OnResponseBody}, ResponseBodyRead)
				e.Required = true
				return e
			}(),
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := begin(plan(t, tc.exts...))
			hook := OnRequest
			if tc.exts[0].has(BeforeSend) {
				hook = BeforeSend
			}
			reply, f := x.Request(context.Background(), hook, &RequestState{Header: http.Header{}})
			if tc.valid != (reply != nil) || tc.valid == (f != nil) {
				t.Fatalf("reply = %+v, failure = %v", reply, f)
			}
		})
	}
}

func TestRequiredExtensionsRunFirstInBeforeSend(t *testing.T) {
	rec := &recorder{}
	cache := ext("cache", func(Hook, *Input) (*Result, error) {
		rec.add("cache")
		return &Result{Op: OpRespond, Status: 200, Body: text("cached")}, nil
	}, []Hook{BeforeSend}, Respond, RespondSuccess)
	cache.Priority = -10
	access := ext("access", func(Hook, *Input) (*Result, error) {
		rec.add("access")
		return &Result{Op: OpRespond, Status: 403, Body: text("denied")}, nil
	}, []Hook{BeforeSend}, RequestBodyRead, Respond)
	access.Required = true
	x := begin(plan(t, cache, access))
	reply, _ := x.Request(context.Background(), BeforeSend, &RequestState{Header: http.Header{}})
	if reply == nil || reply.Status != 403 || !reflect.DeepEqual(rec.calls, []string{"access"}) {
		t.Fatalf("reply = %+v, calls = %v", reply, rec.calls)
	}
}

func TestPlanRejectsBypassAndInvalidCombinations(t *testing.T) {
	required := ext("access", cont, []Hook{BeforeSend}, RequestBodyRead, Respond)
	required.Required = true
	earlyCache := ext("cache", cont, []Hook{OnRequest}, Respond, RespondSuccess)
	if _, err := NewPlan([]*Extension{required, earlyCache}, Limits{}); err == nil {
		t.Fatal("plan allowed a success reply before a required extension")
	}
	writer := ext("w", cont, []Hook{OnRequestBody}, RequestBodyRead, RequestBodyWrite)
	writer.Required = true
	open := ext("o", cont, []Hook{OnRequest})
	open.Required, open.FailOpen = true, true
	for name, e := range map[string]*Extension{
		"required writer":        writer,
		"required fail open":     open,
		"body hook without read": ext("b", cont, []Hook{OnRequestBody}),
		"write without read":     ext("b", cont, []Hook{OnRequest}, RequestBodyWrite),
		"messages without read":  ext("m", cont, []Hook{OnMessage}),
		"framings without message": func() *Extension {
			e := ext("f", cont, []Hook{OnRequest})
			e.Framings = map[Framing]bool{SSE: true}
			return e
		}(),
		"unknown hook": ext("h", cont, []Hook{"onSomething"}),
	} {
		if _, err := NewPlan([]*Extension{e}, Limits{}); err == nil {
			t.Errorf("%s: plan accepted", name)
		}
	}
	if _, err := NewPlan([]*Extension{ext("a", cont, []Hook{OnRequest}), ext("a", cont, []Hook{OnRequest})}, Limits{}); err == nil {
		t.Error("duplicate ids accepted")
	}
}

func TestHeadersAreProtectedAndHidden(t *testing.T) {
	var seen *RequestView
	e := ext("h", func(_ Hook, in *Input) (*Result, error) {
		seen = in.Request
		return &Result{Op: OpReplace, Headers: http.Header{"X-Added": {"1"}}, RemoveHeaders: []string{"X-Remove"}}, nil
	}, []Hook{OnRequest}, RequestHeadersWrite)
	x := begin(plan(t, e))
	st := &RequestState{Query: "alt=sse&key=secret", Header: http.Header{"Authorization": {"Bearer s"}, "X-Remove": {"1"}, "X-Goog-Api-Key": {"k"}}}
	if _, f := x.Request(context.Background(), OnRequest, st); f != nil {
		t.Fatal(f)
	}
	if seen.Headers.Get("Authorization") != "" || seen.Headers.Get("X-Goog-Api-Key") != "" || seen.Query != "alt=sse&key=REDACTED" {
		t.Fatalf("module saw secrets: %+v", seen)
	}
	if st.Header.Get("Authorization") != "Bearer s" || st.Header.Get("X-Added") != "1" || st.Header.Get("X-Remove") != "" {
		t.Fatalf("headers = %v", st.Header)
	}

	for _, name := range []string{"Authorization", "Host", "Content-Length", "bad name", "Transfer-Encoding"} {
		e := ext("h", func(Hook, *Input) (*Result, error) {
			return &Result{Op: OpReplace, Headers: http.Header{name: {"x"}}}, nil
		}, []Hook{OnRequest}, RequestHeadersWrite)
		st := &RequestState{Header: http.Header{"Authorization": {"Bearer s"}}}
		if _, f := begin(plan(t, e)).Request(context.Background(), OnRequest, st); f == nil {
			t.Errorf("editing %q was accepted", name)
		}
		if st.Header.Get("Authorization") != "Bearer s" || len(st.Header) != 1 {
			t.Errorf("rejected edit of %q changed headers: %v", name, st.Header)
		}
	}
}

func TestRunnerErrorsMapToStatus(t *testing.T) {
	slow := ext("slow", func(Hook, *Input) (*Result, error) { time.Sleep(50 * time.Millisecond); return nil, nil }, []Hook{OnRequest})
	slow.Timeout = time.Millisecond
	slow.Runner = RunnerFunc(func(ctx context.Context, _ Hook, _ *Input) (*Result, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	busy := ext("busy", func(Hook, *Input) (*Result, error) { return nil, ErrSaturated }, []Hook{OnRequest})
	for e, want := range map[*Extension]int{slow: http.StatusGatewayTimeout, busy: http.StatusServiceUnavailable} {
		_, f := begin(plan(t, e)).Request(context.Background(), OnRequest, &RequestState{Header: http.Header{}})
		if f == nil || f.Status != want {
			t.Errorf("%s: failure = %v, want status %d", e.ID, f, want)
		}
	}
}

func sse(event, data string) Message {
	return Message{Direction: Response, Framing: SSE, Data: text(data), SSE: &SSEFields{Event: event}}
}

func data(t *testing.T, msgs []Message) []string {
	t.Helper()
	var out []string
	for _, m := range msgs {
		b, err := m.Data.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

func TestMessagesEmitDropAndFilters(t *testing.T) {
	appender := func(id string) *Extension {
		return ext(id, func(_ Hook, in *Input) (*Result, error) {
			b, _ := in.Message.Data.Bytes()
			m := *in.Message
			m.Data = text(string(b) + id)
			return &Result{Op: OpReplace, Message: &m}, nil
		}, []Hook{OnMessage}, ResponseMessagesRead, ResponseMessagesWrite)
	}
	emitter := ext("e", func(_ Hook, in *Input) (*Result, error) {
		return &Result{Op: OpEmit, Messages: []Message{*in.Message, {Data: text("extra")}}}, nil
	}, []Hook{OnMessage}, ResponseMessagesRead, ResponseMessagesWrite)
	// Response order is reversed: z runs first, then the emitter, then a.
	z := appender("z")
	z.Priority = 2
	emitter.Priority = 1
	x := begin(plan(t, appender("a"), emitter, z))
	out, changed, abort, f := x.Messages(context.Background(), sse("delta", "x"))
	if f != nil || abort != nil || !changed {
		t.Fatal(f, abort)
	}
	if got := data(t, out); !reflect.DeepEqual(got, []string{"xza", "extraa"}) {
		t.Fatalf("got %v", got)
	}

	dropper := ext("d", func(Hook, *Input) (*Result, error) { return &Result{Op: OpDrop}, nil }, []Hook{OnMessage}, ResponseMessagesRead, ResponseMessagesWrite)
	dropper.SSEEvents = map[string]bool{"ping": true}
	x = begin(plan(t, dropper))
	if out, _, _, _ := x.Messages(context.Background(), sse("ping", "1")); len(out) != 0 {
		t.Fatalf("ping not dropped: %v", out)
	}
	if out, changed, _, _ := x.Messages(context.Background(), sse("delta", "1")); len(out) != 1 || changed {
		t.Fatalf("filtered event changed: %v", out)
	}

	reader := ext("r", func(Hook, *Input) (*Result, error) { return &Result{Op: OpDrop}, nil }, []Hook{OnMessage}, ResponseMessagesRead)
	if _, _, _, f := begin(plan(t, reader)).Messages(context.Background(), sse("d", "1")); f == nil {
		t.Fatal("drop without write permission accepted")
	}

	flood := ext("f", func(_ Hook, in *Input) (*Result, error) {
		return &Result{Op: OpEmit, Messages: make([]Message, 65)}, nil
	}, []Hook{OnMessage}, ResponseMessagesRead, ResponseMessagesWrite)
	if _, _, _, f := begin(plan(t, flood)).Messages(context.Background(), sse("d", "1")); f == nil {
		t.Fatal("emit above the limit accepted")
	}
}

func TestMessageValidation(t *testing.T) {
	for name, m := range map[string]Message{
		"sse event with newline": {Data: text("x"), SSE: &SSEFields{Event: "a\nb"}},
		"missing data":           {SSE: &SSEFields{}},
	} {
		e := ext("v", func(Hook, *Input) (*Result, error) { mm := m; return &Result{Op: OpReplace, Message: &mm}, nil },
			[]Hook{OnMessage}, ResponseMessagesRead, ResponseMessagesWrite)
		if _, _, _, f := begin(plan(t, e)).Messages(context.Background(), sse("d", "1")); f == nil {
			t.Errorf("%s accepted", name)
		}
	}
	nd := ext("n", func(Hook, *Input) (*Result, error) {
		return &Result{Op: OpReplace, Message: &Message{Data: text("a\nb")}}, nil
	},
		[]Hook{OnMessage}, ResponseMessagesRead, ResponseMessagesWrite)
	msg := Message{Direction: Response, Framing: NDJSON, Data: text("{}")}
	if _, _, _, f := begin(plan(t, nd)).Messages(context.Background(), msg); f == nil {
		t.Error("ndjson line break accepted")
	}
}

func TestStateIsPrivateAndCleared(t *testing.T) {
	counter := func(id string) *Extension {
		return ext(id, func(h Hook, in *Input) (*Result, error) {
			s := in.State + id
			return &Result{Op: OpContinue, State: &s}, nil
		}, []Hook{OnRequest, OnResponse, OnClose})
	}
	var closeState []string
	a, b := counter("a"), counter("b")
	for _, e := range []*Extension{a, b} {
		inner := e.Runner
		e.Runner = RunnerFunc(func(ctx context.Context, h Hook, in *Input) (*Result, error) {
			if h == OnClose {
				closeState = append(closeState, in.State)
			}
			return inner.Run(ctx, h, in)
		})
	}
	x := begin(plan(t, a, b))
	x.Request(context.Background(), OnRequest, &RequestState{Header: http.Header{}})
	x.Response(context.Background(), OnResponse, &ResponseState{Header: http.Header{}})
	x.Finish(Outcome{Reason: "complete"})
	x.Finish(Outcome{Reason: "complete"})
	sortStrings(closeState)
	if !reflect.DeepEqual(closeState, []string{"aa", "bb"}) {
		t.Fatalf("close states = %v", closeState)
	}
	if len(x.state) != 0 {
		t.Fatal("state kept after finish")
	}
}

func sortStrings(s []string) {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

func TestUncovered(t *testing.T) {
	policy := ext("p", cont, []Hook{OnMessage}, ResponseMessagesRead)
	policy.Required = true
	policy.Framings = map[Framing]bool{SSE: true}
	x := begin(plan(t, policy))
	if x.Uncovered(Response, SSE) != nil {
		t.Fatal("sse is covered")
	}
	if x.Uncovered(Response, WebSocket) == nil || x.Uncovered(Response, "") == nil {
		t.Fatal("websocket and whole bodies bypass the policy")
	}
	if x.Uncovered(Request, "") != nil {
		t.Fatal("request side is not inspected by the policy")
	}
}

func TestStreamEndEmitsThroughRemainingParticipants(t *testing.T) {
	ender := ext("end", func(h Hook, in *Input) (*Result, error) {
		return &Result{Op: OpEmit, Messages: []Message{{Data: text("[DONE]")}}}, nil
	}, []Hook{OnStreamEnd}, ResponseMessagesRead, ResponseMessagesWrite)
	upper := ext("up", func(_ Hook, in *Input) (*Result, error) {
		b, _ := in.Message.Data.Bytes()
		m := *in.Message
		m.Data = text(strings.ToLower(string(b)))
		return &Result{Op: OpReplace, Message: &m}, nil
	}, []Hook{OnMessage}, ResponseMessagesRead, ResponseMessagesWrite)
	ender.Priority = 1 // response order: ender first, then up
	out, abort, f := begin(plan(t, upper, ender)).StreamEnd(context.Background(), Response, SSE)
	if f != nil || abort != nil || !reflect.DeepEqual(data(t, out), []string{"[done]"}) {
		t.Fatalf("out = %v, %v, %v", out, abort, f)
	}
}

func TestStreamEndAbortKeepsEarlierEmissions(t *testing.T) {
	first := ext("first", func(Hook, *Input) (*Result, error) {
		return &Result{Op: OpEmit, Messages: []Message{{Data: text("first")}}}, nil
	}, []Hook{OnStreamEnd}, ResponseMessagesRead, ResponseMessagesWrite)
	second := ext("second", func(Hook, *Input) (*Result, error) {
		return &Result{Op: OpAbort, Reason: "blocked", Messages: []Message{{Data: text("blocked")}}}, nil
	}, []Hook{OnStreamEnd}, ResponseMessagesRead, ResponseMessagesWrite)
	first.Priority = 1
	out, abort, failure := begin(plan(t, second, first)).StreamEnd(context.Background(), Response, SSE)
	if failure != nil || abort == nil || !reflect.DeepEqual(data(t, abort.Messages), []string{"first", "blocked"}) {
		t.Fatalf("out=%v abort=%v failure=%v", out, abort, failure)
	}
}

func FuzzResult(f *testing.F) {
	f.Add([]byte(`{"op":"replace","headers":{"X-A":["1"]}}`))
	f.Add([]byte(`{"op":"replace","headers":{"Authorization":["x"]}}`))
	f.Add([]byte(`{"op":"patch","patch":[{"op":"replace","path":"/a","value":2}]}`))
	f.Add([]byte(`{"op":"respond","status":200,"body":{"json":{"a":1}}}`))
	f.Add([]byte(`{"op":"emit","messages":[{"data":{"text":"x"}},{"data":{"base64":"AA=="}}]}`))
	f.Add([]byte(`{"op":"replace","message":{"data":{"text":"x"},"sse":{"event":"e","retry":1}}}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		var res Result
		if json.Unmarshal(raw, &res) != nil {
			return
		}
		all := []Permission{RequestHeadersWrite, RequestBodyRead, RequestBodyWrite, ResponseMessagesRead, ResponseMessagesWrite, Respond}
		run := func(Hook, *Input) (*Result, error) { r := res; return &r, nil }
		p := plan(t, ext("f", run, []Hook{OnRequest, OnRequestBody, OnMessage}, all...))
		x := begin(p)
		st := &RequestState{Header: http.Header{"Authorization": {"Bearer s"}, "Host": {"h"}}, Body: []byte(`{"a":1}`), HasBody: true}
		x.Request(context.Background(), OnRequest, st)
		x.Request(context.Background(), OnRequestBody, st)
		if st.Header.Get("Authorization") != "Bearer s" || st.Header.Get("Host") != "h" {
			t.Fatalf("protected headers changed: %v", st.Header)
		}
		if int64(len(st.Body)) > p.Limits.BodyBytes {
			t.Fatal("body above the limit")
		}
		out, _, _, _ := begin(p).Messages(context.Background(), sse("d", `{"a":1}`))
		for _, m := range out {
			if err := x.checkMessage(m); err != nil {
				t.Fatalf("invalid message accepted: %v", err)
			}
		}
	})
}
