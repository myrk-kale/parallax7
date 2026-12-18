package gateway

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/myrk-kale/parallax7/internal/extension"
)

// routeHandler serves one backend, sending requests with matching extensions through
// the extension pipeline and the rest through the direct proxy.
type routeHandler struct {
	name      string
	target    *url.URL
	transport http.RoundTripper
	plan      *extension.Plan
	direct    http.Handler
	inflight  chan struct{}
}

func (rt *routeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := rt.plan.Select(rt.name, r.Method, r.URL.EscapedPath())
	if len(parts) == 0 {
		rt.direct.ServeHTTP(w, r)
		return
	}
	select {
	case rt.inflight <- struct{}{}:
		defer func() { <-rt.inflight }()
	default:
		writeLocalError(w, rt.name, http.StatusServiceUnavailable, "gateway saturated")
		return
	}
	ex := &exchange{route: rt, x: rt.plan.Begin(rt.name, parts), w: &recorder{ResponseWriter: w}, r: r}
	if access, ok := w.(*accessWriter); ok {
		access.exchange = ex.x
	}
	ex.serve()
}

// exchange is the state of one request on the extension path.
type exchange struct {
	route    *routeHandler
	x        *extension.Exchange
	w        *recorder
	r        *http.Request
	outcome  extension.Outcome
	body     *unitStream
	upgraded bool
}

func (e *exchange) serve() {
	e.outcome.Reason = "complete"
	defer func() {
		e.outcome.Status = e.w.status
		if e.outcome.Status == 0 && e.upgraded {
			e.outcome.Status = http.StatusSwitchingProtocols
		}
		if v := recover(); v != nil {
			e.outcome.Reason = "aborted"
			e.x.Finish(e.outcome)
			panic(v)
		}
		if e.outcome.Reason == "complete" && e.r.Context().Err() != nil {
			e.outcome.Reason = "canceled"
		}
		e.x.Finish(e.outcome)
	}()
	if !e.prepare() {
		return
	}
	proxy := newProxy(e.route.name, e.route.target, e.route.transport)
	proxy.FlushInterval = -1
	proxy.ModifyResponse = e.modifyResponse
	proxy.ErrorHandler = e.upstreamError
	e.outcome.Origin = "upstream"
	proxy.ServeHTTP(e.w, e.r)
}

// prepare runs the request hooks. It returns false when a reply or a failure
// was already written.
func (e *exchange) prepare() bool {
	ctx, r, x := e.r.Context(), e.r, e.x
	st := &extension.RequestState{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Header: r.Header.Clone()}
	if !e.step(x.Request(ctx, extension.OnRequest, st)) {
		return false
	}

	upgrade := isWebSocketUpgrade(r)
	hasBody := r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0
	var raw []byte
	decoded := false
	if x.NeedsRequestBody() {
		st.HasBody = true
		if hasBody {
			data, over, err := readLimited(r.Body, x.Limits().BodyBytes)
			switch {
			case err != nil:
				e.fail(&extension.Failure{Status: http.StatusBadRequest, Err: errors.New("cannot read request body")})
				return false
			case over:
				if !x.FailOpen(extension.BodyReaders) {
					e.fail(&extension.Failure{Status: http.StatusRequestEntityTooLarge, Err: errors.New("request body exceeds the limit")})
					return false
				}
				st.HasBody = false
				r.Body = replay(data, r.Body)
			default:
				raw = data
				body, ok := decodeBody(data, r.Header.Get("Content-Encoding"), x.Limits().BodyBytes)
				if !ok {
					if !x.FailOpen(extension.BodyReaders) {
						e.fail(&extension.Failure{Status: http.StatusUnsupportedMediaType, Err: errors.New("request content encoding is not supported")})
						return false
					}
					st.HasBody = false
					r.Body = io.NopCloser(bytes.NewReader(data))
				} else {
					st.Body, decoded = body, true
				}
			}
		}
		if st.HasBody && !e.step(x.Request(ctx, extension.OnRequestBody, st)) {
			return false
		}
	}

	if upgrade {
		if !e.step(x.Request(ctx, extension.OnUpgrade, st)) {
			return false
		}
		for _, d := range []extension.Direction{extension.Request, extension.Response} {
			if p := x.Uncovered(d, extension.WebSocket); p != nil {
				e.fail(&extension.Failure{Extension: p.ID, Required: true, Status: http.StatusForbidden, Err: errors.New("websocket messages are not covered by a required extension")})
				return false
			}
		}
		if x.UsesMessages(extension.Request, extension.WebSocket) || x.UsesMessages(extension.Response, extension.WebSocket) {
			st.Header.Del("Sec-WebSocket-Extensions")
		}
	} else if hasBody && x.Uncovered(extension.Request, requestFraming(r, x)) != nil {
		p := x.Uncovered(extension.Request, requestFraming(r, x))
		e.fail(&extension.Failure{Extension: p.ID, Required: true, Status: http.StatusForbidden, Err: errors.New("request body is not covered by a required extension")})
		return false
	}

	if !e.step(x.Request(ctx, extension.BeforeSend, st)) {
		return false
	}

	r.Header = st.Header
	if decoded {
		body := raw
		if st.BodyChanged {
			body = st.Body
			r.Header.Del("Content-Encoding")
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.TransferEncoding = nil
		r.Header.Del("Content-Length")
	}
	if !upgrade {
		if f := requestFraming(r, x); f != "" {
			e.body = newUnitStream(ctx, x, r.Body, extension.Request, f)
			r.Body = e.body
			r.ContentLength = -1
			r.Header.Del("Content-Length")
		}
		if x.ReadsResponse() {
			r.Header.Set("Accept-Encoding", "identity")
		}
	}
	return true
}

// step reports whether the pipeline may continue after a hook chain.
func (e *exchange) step(reply *extension.Reply, f *extension.Failure) bool {
	switch {
	case f != nil:
		e.fail(f)
		return false
	case reply != nil:
		e.reply(reply)
		return false
	}
	return true
}

func (e *exchange) reply(reply *extension.Reply) {
	e.outcome.Origin = "extension"
	h := e.w.Header()
	for k, v := range reply.Header {
		h[k] = v
	}
	h.Set("Content-Length", strconv.Itoa(len(reply.Body)))
	e.w.WriteHeader(reply.Status)
	_, _ = e.w.Write(reply.Body)
}

func (e *exchange) fail(f *extension.Failure) {
	e.outcome.Origin = "gateway"
	if f.Extension != "" && f.Status >= 500 {
		e.outcome.Reason = "failed"
		info := extension.ErrorInfo{Kind: "extension", Message: http.StatusText(f.Status), Extension: f.Extension}
		if reply := e.x.Error(e.r.Context(), info, !f.Required); reply != nil {
			e.reply(reply)
			return
		}
	}
	msg := f.Err.Error()
	if f.Extension != "" {
		msg = fmt.Sprintf("extension %q: %s", f.Extension, msg)
		if errors.Is(f.Err, extension.ErrTimeout) || errors.Is(f.Err, extension.ErrSaturated) || f.Status == http.StatusInternalServerError {
			msg = fmt.Sprintf("extension %q failed", f.Extension)
		}
	}
	writeLocalError(e.w, e.route.name, f.Status, msg)
}

func (e *exchange) upstreamError(w http.ResponseWriter, r *http.Request, err error) {
	var f *extension.Failure
	if errors.As(err, &f) {
		e.fail(f)
		return
	}
	if e.body != nil && e.body.failure != nil {
		e.fail(e.body.failure)
		return
	}
	if r.Context().Err() != nil {
		e.outcome.Reason = "canceled"
		return
	}
	e.outcome.Origin = "gateway"
	if reply := e.x.Error(r.Context(), extension.ErrorInfo{Kind: "upstream", Message: "upstream unavailable"}, true); reply != nil {
		e.reply(reply)
		return
	}
	writeLocalError(w, e.route.name, http.StatusBadGateway, "upstream unavailable")
}

func (e *exchange) modifyResponse(res *http.Response) error {
	ctx, x := e.r.Context(), e.x
	if e.route.name == "cursor" {
		if err := checkCursorResponse(res); err != nil {
			return err
		}
	}
	if res.StatusCode == http.StatusSwitchingProtocols {
		return e.upgradeResponse(res)
	}
	st := &extension.ResponseState{Status: res.StatusCode, Header: res.Header.Clone()}
	reply, f := x.Response(ctx, extension.OnResponse, st)
	if f != nil {
		return f
	}
	if reply != nil {
		e.replace(res, reply)
		return nil
	}
	if st.Status != res.StatusCode {
		res.StatusCode = st.Status
		res.Status = fmt.Sprintf("%d %s", st.Status, http.StatusText(st.Status))
	}
	res.Header = st.Header
	if e.r.Method == http.MethodHead || res.StatusCode == http.StatusNoContent || res.StatusCode == http.StatusNotModified {
		return nil
	}
	success := res.StatusCode >= 200 && res.StatusCode < 300
	framing := framingOf(res.Header.Get("Content-Type"))
	if e.route.name == "cursor" {
		framing = extension.Connect
	}
	whole := framing == ""
	if whole && !x.NeedsResponseBody() && x.UsesMessages(extension.Response, extension.Chunk) {
		framing = extension.Chunk
	}
	if p := x.Uncovered(extension.Response, framing); p != nil && success {
		return &extension.Failure{Extension: p.ID, Required: true, Status: http.StatusBadGateway, Err: errors.New("response content is not covered by a required extension")}
	}
	switch {
	case framing != "" && x.UsesMessages(extension.Response, framing):
		if !identity(res.Header.Get("Content-Encoding")) {
			if x.FailOpen(extension.MessageReaders(extension.Response, framing)) {
				return nil
			}
			return &extension.Failure{Status: http.StatusBadGateway, Err: errors.New("response content encoding is not supported")}
		}
		e.streamResponse(res, framing)
	case whole && x.NeedsResponseBody():
		return e.bufferResponse(res, st)
	}
	return nil
}

func identity(encoding string) bool {
	encoding = strings.TrimSpace(encoding)
	return encoding == "" || strings.EqualFold(encoding, "identity")
}

func (e *exchange) streamResponse(res *http.Response, f extension.Framing) {
	res.Body = newUnitStream(e.r.Context(), e.x, res.Body, extension.Response, f)
	res.ContentLength = -1
	for _, h := range []string{"Content-Length", "Content-Md5", "Digest", "Etag"} {
		res.Header.Del(h)
	}
}

func (e *exchange) bufferResponse(res *http.Response, st *extension.ResponseState) error {
	x := e.x
	data, over, err := readLimited(res.Body, x.Limits().BodyBytes)
	if err != nil {
		return err
	}
	if over {
		if x.FailOpen(extension.ResponseBodyReaders) {
			res.Body = replay(data, res.Body)
			return nil
		}
		return &extension.Failure{Status: http.StatusBadGateway, Err: errors.New("response body exceeds the limit")}
	}
	_ = res.Body.Close()
	body, ok := decodeBody(data, res.Header.Get("Content-Encoding"), x.Limits().BodyBytes)
	if !ok {
		if x.FailOpen(extension.ResponseBodyReaders) {
			setBody(res, data)
			return nil
		}
		return &extension.Failure{Status: http.StatusBadGateway, Err: errors.New("response content encoding is not supported")}
	}
	st.Body, st.HasBody = body, true
	reply, f := x.Response(e.r.Context(), extension.OnResponseBody, st)
	if f != nil {
		return f
	}
	if reply != nil {
		e.replace(res, reply)
		return nil
	}
	if st.BodyChanged {
		for _, h := range []string{"Content-Encoding", "Content-Md5", "Digest", "Etag"} {
			res.Header.Del(h)
		}
		data = st.Body
	}
	setBody(res, data)
	return nil
}

func (e *exchange) replace(res *http.Response, reply *extension.Reply) {
	_ = res.Body.Close()
	e.outcome.Origin = "extension"
	res.StatusCode = reply.Status
	res.Status = fmt.Sprintf("%d %s", reply.Status, http.StatusText(reply.Status))
	res.Header = reply.Header.Clone()
	res.Trailer = nil
	setBody(res, reply.Body)
}

func setBody(res *http.Response, body []byte) {
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))
	res.TransferEncoding = nil
	res.Header.Set("Content-Length", strconv.Itoa(len(body)))
}

func (e *exchange) upgradeResponse(res *http.Response) error {
	x := e.x
	e.upgraded = true
	in := x.UsesMessages(extension.Request, extension.WebSocket)
	out := x.UsesMessages(extension.Response, extension.WebSocket)
	if !in && !out {
		return nil
	}
	if res.Header.Get("Sec-WebSocket-Extensions") != "" {
		open := x.FailOpen(extension.MessageReaders(extension.Request, extension.WebSocket)) &&
			x.FailOpen(extension.MessageReaders(extension.Response, extension.WebSocket))
		if open {
			return nil
		}
		return &extension.Failure{Status: http.StatusBadGateway, Err: errors.New("provider negotiated an unsupported websocket extension")}
	}
	conn, ok := res.Body.(io.ReadWriteCloser)
	if !ok {
		return &extension.Failure{Status: http.StatusBadGateway, Err: errors.New("upgrade response is not a connection")}
	}
	res.Body = newWebSocketConn(e.r.Context(), x, conn, in, out)
	return nil
}

// recorder keeps the status written to the client.
type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 || r.status < 200 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Flush() {
	_ = http.NewResponseController(r.ResponseWriter).Flush()
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func isWebSocketUpgrade(r *http.Request) bool {
	return headerHasToken(r.Header, "Connection", "upgrade") && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func framingOf(contentType string) extension.Framing {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	switch mt {
	case "text/event-stream":
		return extension.SSE
	case "application/x-ndjson", "application/ndjson", "application/jsonl", "application/x-jsonlines", "application/jsonlines":
		return extension.NDJSON
	}
	return ""
}

// requestFraming selects how a request body is split for message hooks.
func requestFraming(r *http.Request, x *extension.Exchange) extension.Framing {
	if f := framingOf(r.Header.Get("Content-Type")); f != "" && x.UsesMessages(extension.Request, f) {
		return f
	}
	if x.UsesMessages(extension.Request, extension.Chunk) {
		return extension.Chunk
	}
	return ""
}

func readLimited(r io.Reader, limit int64) ([]byte, bool, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, false, err
	}
	return data, int64(len(data)) > limit, nil
}

type replayBody struct {
	io.Reader
	io.Closer
}

func replay(prefix []byte, rest io.ReadCloser) io.ReadCloser {
	return replayBody{Reader: io.MultiReader(bytes.NewReader(prefix), rest), Closer: rest}
}

func decodeBody(raw []byte, encoding string, limit int64) ([]byte, bool) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return raw, true
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, false
		}
		out, err := io.ReadAll(io.LimitReader(zr, limit+1))
		if err != nil || int64(len(out)) > limit {
			return nil, false
		}
		return out, true
	}
	return nil, false
}
