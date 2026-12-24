package protocol

import (
	"bytes"
	"io"
	"math/rand"
	"net"
	"strings"
	"sync/atomic"
	"testing"
)

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(b)
	return b
}

func TestCompress_RoundTrip(t *testing.T) {
	data := []byte(strings.Repeat("compressible ", 10_000))
	small := compress(data)
	if small == nil {
		t.Fatal("compress = nil for very compressible data")
	}
	got, err := decodeWire(EncodingFlate, small, int64(len(data)))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("decodeWire = %d bytes, err %v, want the original %d", len(got), err, len(data))
	}
	if compress(randomBytes(100_000)) != nil {
		t.Error("compress kept a result that saves nothing")
	}
}

func TestDecodeWire_RejectsBadInput(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 10_000)
	small := compress(data)
	for _, tc := range []struct {
		name, encoding string
		wire           []byte
		size           int64
	}{
		{"raw size mismatch", EncodingRaw, []byte("abc"), 4},
		{"declared too small", EncodingFlate, small, 9_999},
		{"declared too large", EncodingFlate, small, 10_001},
		{"implausibly large", EncodingFlate, small, 1 << 50},
		{"negative size", EncodingFlate, small, -1},
		{"truncated", EncodingFlate, small[:len(small)/2], 10_000},
		{"garbage", EncodingFlate, randomBytes(100), 1000},
		{"unknown encoding", "zstd", small, 10_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeWire(tc.encoding, tc.wire, tc.size); err == nil {
				t.Error("err = nil, want an error")
			}
		})
	}
}

func TestReadWire(t *testing.T) {
	big := randomBytes(9 << 20) // past the size that's allocated up front
	if got, err := readWire(bytes.NewReader(big), int64(len(big))); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("readWire = %d bytes, err %v", len(got), err)
	}
	for _, n := range []int64{-1, 10, 1 << 40} {
		if _, err := readWire(strings.NewReader("short"), n); err == nil || err == io.EOF {
			t.Errorf("readWire(%d) err = %v, want an error other than a clean EOF", n, err)
		}
	}
}

// countingConn counts the bytes written to a connection.
type countingConn struct {
	net.Conn
	n atomic.Int64
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// TestClient_PutEncodings checks what actually crosses the wire, and that
// the handler gets the same body whichever way it was sent.
func TestClient_PutEncodings(t *testing.T) {
	text := []byte(strings.Repeat("compressible ", 10_000))
	noise := randomBytes(len(text))
	for _, tc := range []struct {
		name           string
		compress       bool
		body           []byte
		wantCompressed bool
	}{
		{"compressible", true, text, true},
		{"incompressible", true, noise, false},
		{"too small to bother", true, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), false},
		{"compression off", false, text, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverConn, clientConn := net.Pipe()
			h := &fakeHandler{}
			go NewServer(serverConn, serverConn, h).Run()
			counted := &countingConn{Conn: clientConn}
			client, err := NewClient(counted)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			client.Compress = tc.compress
			if _, err := client.Put([]byte("a"), []byte("o"), bytes.NewReader(tc.body), int64(len(tc.body))); err != nil {
				t.Fatalf("Put: %v", err)
			}
			sent := counted.n.Load()
			client.Close()
			if !bytes.Equal(h.putBodies[0], tc.body) {
				t.Error("handler got a different body than was put")
			}
			if got := h.puts[0].Compressed != nil; got != tc.wantCompressed {
				t.Errorf("arrived compressed = %v, want %v", got, tc.wantCompressed)
			}
			limit := int64(len(tc.body)) + 300 // control line; base64 would exceed this
			if tc.wantCompressed {
				limit = int64(len(tc.body)) / 10
			}
			if sent > limit {
				t.Errorf("sent %d bytes for a %d-byte body, want at most %d", sent, len(tc.body), limit)
			}
		})
	}
}

// TestServer_BadCompressedPutFailsOnlyThatRequest: the framing is intact, so
// the session has to survive.
func TestServer_BadCompressedPutFailsOnlyThatRequest(t *testing.T) {
	h := &fakeHandler{}
	in := strings.NewReader(`{"ID":1,"Command":"put","ActionID":"YQ==","OutputID":"Yg==","BodySize":100,"BodyEncoding":"flate","WireSize":5}` + "\njunk!" +
		`{"ID":2,"Command":"get","ActionID":"YQ=="}` + "\n" + `{"ID":3,"Command":"close"}` + "\n")
	var out bytes.Buffer
	if err := NewServer(in, &out, h).Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	resps := decodeResponses(t, &out)
	if len(resps) != 4 || resps[1].Err == "" || !resps[2].Miss || resps[2].Err != "" {
		t.Errorf("responses = %+v, want an error for the put and a clean miss for the get", resps)
	}
	if len(h.puts) != 0 {
		t.Error("the handler was given a body that doesn't decode")
	}
}
