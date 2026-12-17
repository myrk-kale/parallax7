package stream

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// splitAll feeds data in chunks of size n and collects framed units the way
// the gateway does while streaming.
func splitAll(data []byte, n int, next func([]byte, bool) int) [][]byte {
	if n <= 0 {
		n = 1
	}
	var pending []byte
	var out [][]byte
	drain := func(atEOF bool) {
		for len(pending) > 0 {
			k := next(pending, atEOF)
			if k == 0 {
				return
			}
			out = append(out, append([]byte(nil), pending[:k]...))
			pending = pending[k:]
		}
	}
	for i := 0; i < len(data); i += n {
		end := min(i+n, len(data))
		pending = append(pending, data[i:end]...)
		drain(false)
	}
	drain(true)
	return out
}

func TestNextSSE(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"lf", "data: a\n\ndata: b\n\n", []string{"data: a\n\n", "data: b\n\n"}},
		{"crlf", "event: x\r\ndata: a\r\n\r\n", []string{"event: x\r\ndata: a\r\n\r\n"}},
		{"cr", "data: a\r\rdata: b\r\r", []string{"data: a\r\r", "data: b\r\r"}},
		{"trailing at eof", "data: a\n\ndata: b", []string{"data: a\n\n", "data: b"}},
		{"keepalive", ": ping\n\n", []string{": ping\n\n"}},
		{"leading blank line", "\ndata: a\n\n", []string{"\n", "data: a\n\n"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, size := range []int{1, 2, 3, len(tc.in)} {
				var got []string
				for _, b := range splitAll([]byte(tc.in), size, NextSSE) {
					got = append(got, string(b))
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("chunk %d: got %q, want %q", size, got, tc.want)
				}
			}
		})
	}
}

func TestNextSSEWaitsForCRLF(t *testing.T) {
	if n := NextSSE([]byte("data: a\r\n\r"), false); n != 0 {
		t.Fatalf("NextSSE returned %d before the line ending was complete", n)
	}
}

func TestParseSSE(t *testing.T) {
	e := ParseSSE([]byte(": comment\nevent: delta\nid: 7\nretry: 1500\ndata: {\"a\":\ndata:1}\nunknown: x\n\n"))
	want := SSEEvent{Event: "delta", ID: "7", HasID: true, Data: "{\"a\":\n1}", HasData: true, Retry: 1500, HasRetry: true}
	if e != want {
		t.Fatalf("got %+v, want %+v", e, want)
	}
	if e := ParseSSE([]byte("id: a\x00b\nretry: 1x\ndata\n\n")); e.HasID || e.HasRetry || !e.HasData || e.Data != "" {
		t.Fatalf("invalid id or retry accepted: %+v", e)
	}
	if got := (SSEEvent{}).Type(); got != "message" {
		t.Fatalf("default type = %q", got)
	}
}

func TestEncodeSSE(t *testing.T) {
	got := string(EncodeSSE(SSEEvent{Event: "delta", ID: "1", HasID: true, Data: "a\nb", HasData: true}))
	want := "event: delta\nid: 1\ndata: a\ndata: b\n\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNDJSONLines(t *testing.T) {
	var got []string
	for _, b := range splitAll([]byte("{\"a\":1}\n{\"b\":2}\r\n{\"c\":3}"), 2, NextLine) {
		content, term := SplitLine(b)
		got = append(got, string(content)+"|"+string(term))
	}
	want := []string{`{"a":1}|` + "\n", `{"b":2}|` + "\r\n", `{"c":3}|`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFrameRoundTrip(t *testing.T) {
	for _, size := range []int{0, 125, 126, 65535, 65536} {
		payload := bytes.Repeat([]byte{'x'}, size)
		for _, masked := range []bool{false, true} {
			raw := AppendFrame(nil, Frame{Fin: true, Opcode: OpBinary, Masked: masked, Payload: payload}, [4]byte{1, 2, 3, 4})
			f, n, err := ParseFrame(raw, 1<<20)
			if err != nil || n != len(raw) || !bytes.Equal(f.Payload, payload) || f.Masked != masked {
				t.Fatalf("size %d masked %v: n=%d err=%v", size, masked, n, err)
			}
			if f, n, err := ParseFrame(raw[:len(raw)-1], 1<<20); n != 0 || err != nil || f.Payload != nil {
				if size > 0 || masked {
					t.Fatalf("partial frame decoded: n=%d err=%v", n, err)
				}
			}
		}
	}
}

func TestParseFrameRejectsInvalid(t *testing.T) {
	cases := map[string][]byte{
		"reserved opcode":       {0x83, 0x00},
		"fragmented control":    {0x09, 0x00},
		"long control":          append([]byte{0x89, 126, 0, 126}, make([]byte, 126)...),
		"64-bit length msb set": {0x82, 127, 0x80, 0, 0, 0, 0, 0, 0, 0},
	}
	for name, raw := range cases {
		if _, _, err := ParseFrame(raw, 1<<20); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: err = %v, want protocol error", name, err)
		}
	}
	if _, _, err := ParseFrame([]byte{0x82, 0x7E, 0x01, 0x00}, 100); !errors.Is(err, ErrTooLarge) {
		t.Errorf("oversized frame: err = %v", err)
	}
}

func TestAssembler(t *testing.T) {
	a := NewAssembler(10)
	if _, _, done, err := a.Add(Frame{Opcode: OpText, Payload: []byte("hel")}); done || err != nil {
		t.Fatal("first fragment completed the message")
	}
	op, p, done, err := a.Add(Frame{Fin: true, Opcode: OpContinuation, Payload: []byte("lo")})
	if !done || err != nil || op != OpText || string(p) != "hello" {
		t.Fatalf("got %v %q %v %v", op, p, done, err)
	}
	if _, _, _, err := a.Add(Frame{Fin: true, Opcode: OpContinuation}); !errors.Is(err, ErrProtocol) {
		t.Fatal("continuation without start accepted")
	}
	if _, _, _, err := a.Add(Frame{Fin: true, Opcode: OpBinary, Payload: make([]byte, 11)}); !errors.Is(err, ErrTooLarge) {
		t.Fatal("oversized message accepted")
	}
	b := NewAssembler(10)
	if _, _, _, err := b.Add(Frame{Fin: true, Opcode: OpText, Payload: []byte{0xff}}); !errors.Is(err, ErrProtocol) {
		t.Fatal("invalid UTF-8 text accepted")
	}
}

func TestClosePayloadTruncatesOnRuneBoundary(t *testing.T) {
	p := ClosePayload(1008, strings.Repeat("é", 100))
	if len(p) > 125 || !strings.HasPrefix(string(p[2:]), "é") || !utf8Valid(p[2:]) {
		t.Fatalf("payload of %d bytes is invalid", len(p))
	}
}

func utf8Valid(b []byte) bool { return strings.ToValidUTF8(string(b), "\uFFFD") == string(b) }

func FuzzSSESplit(f *testing.F) {
	for _, seed := range []string{"data: a\n\n", "event: x\r\ndata: y\r\n\r\n", "data: a\r\rdata: b", ":\n\n\n", "\r\r\n"} {
		f.Add([]byte(seed), uint8(1))
	}
	f.Fuzz(func(t *testing.T, data []byte, size uint8) {
		whole := splitAll(data, len(data), NextSSE)
		chunked := splitAll(data, int(size), NextSSE)
		if !reflect.DeepEqual(whole, chunked) {
			t.Fatalf("chunked split differs:\nwhole   %q\nchunked %q", whole, chunked)
		}
		if got := bytes.Join(whole, nil); !bytes.Equal(got, data) {
			t.Fatalf("units do not cover the input: %q", got)
		}
		for _, block := range whole {
			ParseSSE(block)
		}
	})
}

func FuzzSSEEncode(f *testing.F) {
	f.Add("delta", "1", "line\nnext", true)
	f.Add("", "", "", false)
	f.Fuzz(func(t *testing.T, event, id, data string, hasID bool) {
		if !ValidSSEField(event) || !ValidSSEField(id) || strings.HasPrefix(event, " ") || strings.HasPrefix(id, " ") {
			t.Skip()
		}
		in := SSEEvent{Event: event, ID: id, HasID: hasID, Data: data, HasData: true}
		if !hasID {
			in.ID = ""
		}
		raw := EncodeSSE(in)
		if NextSSE(raw, false) != len(raw) {
			t.Fatalf("encoded event is not one unit: %q", raw)
		}
		got := ParseSSE(raw)
		want := in
		want.Data = strings.Join(splitLines(data), "\n")
		if got != want {
			t.Fatalf("round trip: got %+v, want %+v", got, want)
		}
	})
}

func FuzzNDJSONSplit(f *testing.F) {
	f.Add([]byte("{}\n{\"a\":1}\r\n\n{"), uint8(2))
	f.Fuzz(func(t *testing.T, data []byte, size uint8) {
		whole := splitAll(data, len(data), NextLine)
		chunked := splitAll(data, int(size), NextLine)
		if !reflect.DeepEqual(whole, chunked) || !bytes.Equal(bytes.Join(whole, nil), data) {
			t.Fatalf("split mismatch: %q vs %q", whole, chunked)
		}
	})
}

func FuzzParseFrame(f *testing.F) {
	f.Add(AppendFrame(nil, Frame{Fin: true, Opcode: OpText, Payload: []byte("hi")}, [4]byte{}))
	f.Add(AppendFrame(nil, Frame{Fin: true, Opcode: OpClose, Masked: true, Payload: ClosePayload(1000, "bye")}, [4]byte{9, 8, 7, 6}))
	f.Add([]byte{0x82, 127, 0, 0, 0, 0, 0, 1, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		fr, n, err := ParseFrame(data, 1<<16)
		if err != nil || n == 0 {
			return
		}
		if n > len(data) {
			t.Fatalf("consumed %d of %d bytes", n, len(data))
		}
		again, m, err := ParseFrame(AppendFrame(nil, fr, [4]byte{1, 2, 3, 4}), 1<<16)
		if err != nil || !bytes.Equal(again.Payload, fr.Payload) || again.Opcode != fr.Opcode || again.Fin != fr.Fin || m == 0 {
			t.Fatalf("re-encoded frame differs: %+v vs %+v (%v)", again, fr, err)
		}
	})
}
