package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Client is a client for the wire protocol Server implements. It's how one
// buildcache process (cacheprog) talks to another (cacheserver) as an
// actual cas.Store client -- see internal/cas/remote.
//
// Client is safe for concurrent use, and concurrent calls share the
// connection: each one writes its request and then waits for the response
// with its ID, without waiting for earlier requests to be answered. That
// matters over a network, where one request at a time would cost a full
// round trip per object. Requests are still written one after another, so a
// large "put" delays whatever is queued behind it; internal/cas/remote uses
// a second connection for uploads for that reason.
//
// Any transport-level failure (a read or write error, a timeout, a
// malformed or mismatched response) leaves the connection in an unknown
// framing state, so the Client marks itself broken and every call, in
// progress or later, fails with that original error instead of trying to
// read a desynced stream. An error the server reports for one request
// (Response.Err) is a *ServerError and leaves the connection usable.
type Client struct {
	// Compress makes Put compress bodies that shrink enough to be worth it.
	// Set it before the first Put, for connections that cross a network.
	Compress bool

	conn io.ReadWriteCloser
	in   *bufio.Reader // read only by readLoop once NewClient returns

	can      map[Cmd]bool
	storeDir string

	closeOnce sync.Once
	closeErr  error

	writeMu sync.Mutex // held while writing one request; taken before mu

	mu      sync.Mutex
	wake    *sync.Cond // signaled when sent, broken or closed changes
	nextID  int64
	pending map[int64]chan result
	// sent counts requests fully written but not yet answered. readLoop
	// only reads while it's nonzero: a connection with an inactivity
	// timeout (see internal/idleconn) would otherwise time out whenever the
	// build goes quiet, or while a long upload is still being written.
	sent   int
	broken error
	closed bool
}

type result struct {
	resp *Response
	wire []byte // the inline body as received, if resp.BodyInline
	err  error
}

// ServerError is an error the server reported for a single request via
// Response.Err. Unlike a transport error, it says nothing about the health
// of the connection.
type ServerError struct {
	Msg string
}

func (e *ServerError) Error() string { return e.Msg }

// NewClient performs the protocol handshake over conn (reading the
// server's startup capabilities announcement) and returns a ready-to-use
// Client. NewClient takes ownership of conn and closes it if the handshake
// fails.
func NewClient(conn io.ReadWriteCloser) (*Client, error) {
	c := &Client{
		conn:    conn,
		in:      bufio.NewReaderSize(conn, 1<<20),
		pending: make(map[int64]chan result),
	}
	c.wake = sync.NewCond(&c.mu)

	resp, _, err := c.readResponse()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("reading startup response: %w", err)
	}
	if resp.ID != 0 {
		conn.Close()
		return nil, fmt.Errorf("expected startup response with ID 0, got %d", resp.ID)
	}
	if len(resp.KnownCommands) == 0 {
		conn.Close()
		return nil, errors.New("server declared no supported commands")
	}
	if resp.Version != ProtocolVersion {
		conn.Close()
		return nil, fmt.Errorf("server speaks buildcache protocol version %d, want %d (upgrade cacheprog and cacheserver together)", resp.Version, ProtocolVersion)
	}

	c.can = make(map[Cmd]bool, len(resp.KnownCommands))
	for _, cmd := range resp.KnownCommands {
		c.can[cmd] = true
	}
	c.storeDir = resp.StoreDir
	go c.readLoop()
	return c, nil
}

// CanGet reports whether the server advertised support for "get".
func (c *Client) CanGet() bool { return c.can[CmdGet] }

// CanPut reports whether the server advertised support for "put". A
// read-only server (see Server.ReadOnly) doesn't.
func (c *Client) CanPut() bool { return c.can[CmdPut] }

// StoreDir returns the cache directory the server advertised at startup,
// or "" if it didn't advertise one (see Response.StoreDir).
func (c *Client) StoreDir() string { return c.storeDir }

// Err returns the error that made the connection unusable, or nil if it's
// still healthy.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.broken
}

// Get sends a "get" request for actionID and returns the server's
// response. A cache miss is reported via Response.Miss, not an error --
// callers should check that field, matching Handler.Get's own contract.
func (c *Client) Get(actionID []byte) (*Response, error) {
	return c.roundTrip(&Request{Command: CmdGet, ActionID: actionID})
}

// Put sends a "put" request storing body (size bytes) under actionID,
// tagged with outputID, and returns the server's response.
func (c *Client) Put(actionID, outputID []byte, body io.Reader, size int64) (*Response, error) {
	return c.roundTrip(&Request{
		Command:  CmdPut,
		ActionID: actionID,
		OutputID: outputID,
		Body:     body,
		BodySize: size,
	})
}

// Close sends a "close" request (if the server advertised support for it
// and the connection is still healthy) and waits for the ack, then closes
// the underlying connection regardless of whether that exchange succeeded
// -- a Close should never leave the connection open.
func (c *Client) Close() error {
	var closeErr error
	c.mu.Lock()
	healthy := c.broken == nil
	c.mu.Unlock()
	if healthy && c.can[CmdClose] {
		_, closeErr = c.roundTrip(&Request{Command: CmdClose})
	}
	c.mu.Lock()
	c.closed = true
	c.wake.Broadcast()
	c.mu.Unlock()
	if err := c.closeConn(); err != nil && closeErr == nil {
		closeErr = err
	}
	return closeErr
}

func (c *Client) closeConn() error {
	c.closeOnce.Do(func() { c.closeErr = c.conn.Close() })
	return c.closeErr
}

// fail marks the connection unusable, fails every call still waiting for a
// response, and closes the connection so nothing stays blocked on it.
func (c *Client) fail(err error) {
	c.mu.Lock()
	if c.broken == nil {
		c.broken = err
	}
	for id, ch := range c.pending {
		delete(c.pending, id)
		ch <- result{err: c.broken}
	}
	c.wake.Broadcast()
	c.mu.Unlock()
	c.closeConn()
}

// readLoop delivers each response to the call waiting for it.
func (c *Client) readLoop() {
	for {
		c.mu.Lock()
		for c.sent == 0 && c.broken == nil && !c.closed {
			c.wake.Wait()
		}
		stop := c.broken != nil || c.closed
		c.mu.Unlock()
		if stop {
			return
		}

		resp, wire, err := c.readResponse()
		if err != nil {
			c.fail(fmt.Errorf("reading response: %w", err))
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[resp.ID]
		if ok {
			delete(c.pending, resp.ID)
			c.sent--
		}
		c.mu.Unlock()
		if !ok {
			c.fail(fmt.Errorf("response ID %d does not match any request in progress", resp.ID))
			return
		}
		ch <- result{resp: resp, wire: wire}
	}
}

func (c *Client) roundTrip(req *Request) (*Response, error) {
	// Validate the body before anything reaches the wire -- see checkBody.
	// A failure here leaves the connection untouched and healthy.
	var body io.Reader
	if req.Command == CmdPut && req.BodySize > 0 {
		b, err := checkBody(req.Body, req.BodySize)
		if err != nil {
			return nil, fmt.Errorf("encoding request body: %w", err)
		}
		if body, err = c.encodeBody(req, b); err != nil {
			return nil, fmt.Errorf("encoding request body: %w", err)
		}
	}

	ch, err := c.send(req, body)
	if err != nil {
		return nil, err
	}
	r := <-ch
	if r.err != nil {
		return nil, r.err
	}
	if r.resp.Err != "" {
		return nil, &ServerError{Msg: r.resp.Err}
	}
	if r.resp.BodyInline {
		// Decoded here rather than in readLoop, so concurrent calls
		// decompress in parallel. The framing was fine even if this fails,
		// so the connection stays usable.
		body, err := decodeWire(r.resp.BodyEncoding, r.wire, r.resp.BodySize)
		if err != nil {
			return nil, fmt.Errorf("decoding response body: %w", err)
		}
		r.resp.Body = bytes.NewReader(body)
	}
	return r.resp, nil
}

// encodeBody chooses how to send body, already checked to be req.BodySize
// bytes long, and returns what to put on the wire.
func (c *Client) encodeBody(req *Request, body io.Reader) (io.Reader, error) {
	req.BodyEncoding, req.WireSize = EncodingRaw, req.BodySize
	if !c.Compress || req.BodySize < minCompressSize || req.BodySize > maxCompressSize {
		return body, nil
	}
	data := make([]byte, req.BodySize)
	if _, err := io.ReadFull(body, data); err != nil {
		return nil, fmt.Errorf("reading body: %w", err)
	}
	if small := compress(data); small != nil {
		req.BodyEncoding, req.WireSize = EncodingFlate, int64(len(small))
		return bytes.NewReader(small), nil
	}
	return bytes.NewReader(data), nil
}

// send assigns req an ID and writes it, returning the channel its result
// will be delivered on.
func (c *Client) send(req *Request, body io.Reader) (<-chan result, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	ch := make(chan result, 1) // buffered: delivery never blocks
	c.mu.Lock()
	if c.broken != nil {
		defer c.mu.Unlock()
		return nil, fmt.Errorf("connection unusable after an earlier error: %w", c.broken)
	}
	c.nextID++
	req.ID = c.nextID
	c.pending[req.ID] = ch
	c.mu.Unlock()

	if err := c.writeRequest(req, body); err != nil {
		c.fail(fmt.Errorf("writing request: %w", err)) // delivers to ch too
		return ch, nil
	}
	c.mu.Lock()
	c.sent++
	c.wake.Signal()
	c.mu.Unlock()
	return ch, nil
}

// writeRequest writes req's JSON line and, if body is non-nil, the
// req.WireSize bytes of it after that.
func (c *Client) writeRequest(req *Request, body io.Reader) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if body == nil {
		_, err := c.conn.Write(b)
		return err
	}

	bw := bufio.NewWriterSize(c.conn, 64<<10)
	if _, err := bw.Write(b); err != nil {
		return err
	}
	if err := writeWire(bw, body, req.WireSize); err != nil {
		return err
	}
	return bw.Flush()
}

// readResponse reads one response's JSON line and, if it declares an inline
// body (see Response.Body's doc comment), the bytes that immediately
// follow it, which roundTrip decodes.
func (c *Client) readResponse() (resp *Response, wire []byte, err error) {
	line, err := readNonBlankLine(c.in, maxControlLine)
	if err != nil {
		return nil, nil, err
	}
	resp = new(Response)
	if err := json.Unmarshal(line, resp); err != nil {
		return nil, nil, fmt.Errorf("decoding response: %w", err)
	}
	if resp.BodyInline {
		if wire, err = readWire(c.in, resp.WireSize); err != nil {
			return nil, nil, err
		}
	}
	return resp, wire, nil
}
