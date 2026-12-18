package gateway

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"testing/iotest"
	"time"

	"github.com/myrk-kale/parallax7/internal/extension"
	"github.com/myrk-kale/parallax7/internal/stream"
)

func testExchange() *extension.Exchange {
	return (&extension.Plan{Limits: extension.Limits{MessageBytes: 65536}}).Begin("test", nil)
}

func TestAbortWaitsForProviderClose(t *testing.T) {
	for _, dir := range []extension.Direction{extension.Request, extension.Response} {
		t.Run(string(dir), func(t *testing.T) {
			back, peer := net.Pipe()
			defer peer.Close()
			peer.SetDeadline(time.Now().Add(2 * time.Second))
			c := newWebSocketConn(context.Background(), testExchange(), back, true, dir == extension.Response)
			defer c.Close()
			done := make(chan []byte, 1)
			go func() {
				if dir == extension.Request {
					c.abort(dir, 1008, "blocked")
				}
				out, _ := io.ReadAll(c)
				done <- out
			}()
			if dir == extension.Response {
				if _, err := peer.Write([]byte{0x80, 0}); err != nil {
					t.Fatal(err)
				}
			}
			buf := make([]byte, 256)
			n, err := peer.Read(buf)
			if err != nil {
				t.Fatal(err)
			}
			f, k, err := stream.ParseFrame(buf[:n], 256)
			if err != nil || k == 0 || !f.Masked || f.Opcode != stream.OpClose {
				t.Fatalf("provider frame %v %v", f, err)
			}
			for _, p := range [][]byte{{0x88}, {0}} {
				if _, err := peer.Write(p); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case out := <-done:
				if c.rerr != errWebSocketClosed {
					t.Fatalf("close acknowledgement not consumed: %v", c.rerr)
				}
				f, k, err := stream.ParseFrame(out, 256)
				if err != nil || k == 0 || f.Masked || f.Opcode != stream.OpClose {
					t.Fatalf("client frame %v %v", f, err)
				}
			case <-time.After(time.Second):
				t.Fatal("close stalled")
			}
		})
	}
}

func TestAbortBlockedProvider(t *testing.T) {
	back, peer := net.Pipe()
	defer peer.Close()
	c := newWebSocketConn(context.Background(), testExchange(), back, true, true)
	defer c.Close()
	done := make(chan struct{})
	go func() { c.abort(extension.Request, 1008, "blocked"); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked close write")
	}
}

type fuzzPeer struct {
	io.Reader
	io.Writer
}

func (fuzzPeer) Close() error { return nil }

func FuzzWebSocketConn(f *testing.F) {
	f.Add([]byte{0x81, 1, 'a'}, []byte{0x82, 1, 'b'})
	f.Add([]byte{0x83, 0}, []byte{0x88, 0})
	f.Fuzz(func(t *testing.T, client, provider []byte) {
		if len(client)+len(provider) > 65536 {
			return
		}
		c := newWebSocketConn(context.Background(), testExchange(), fuzzPeer{iotest.HalfReader(bytes.NewReader(provider)), io.Discard}, true, true)
		defer c.Close()
		_, _ = io.Copy(c, iotest.HalfReader(bytes.NewReader(client)))
		_, _ = io.Copy(io.Discard, c)
	})
}

func FuzzUnitStream(f *testing.F) {
	f.Add([]byte("data: hi\r\n\r\n"))
	f.Add([]byte("{}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 65536 {
			return
		}
		for _, frame := range []extension.Framing{extension.SSE, extension.NDJSON, extension.Chunk} {
			s := newUnitStream(context.Background(), testExchange(), io.NopCloser(iotest.HalfReader(bytes.NewReader(data))), extension.Response, frame)
			out, err := io.ReadAll(s)
			if err != nil || !bytes.Equal(out, data) {
				t.Fatalf("%s pass-through changed bytes: %v", frame, err)
			}
		}
	})
}
