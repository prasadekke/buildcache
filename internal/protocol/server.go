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

// Handler implements the actual cache backend logic against parsed
// requests. Implementations must be safe for concurrent use: Server.Run
// calls them from several goroutines at once.
type Handler interface {
	// Get looks up req.ActionID and populates resp (Miss, OutputID,
	// DiskPath, Size, Time) accordingly, or returns an error.
	Get(req *Request, resp *Response) error

	// Put stores req.Body (req.BodySize bytes) under req.ActionID /
	// req.OutputID and populates resp.DiskPath with the local file it was
	// written to.
	Put(req *Request, resp *Response) error
}

// Server runs the GOCACHEPROG read/dispatch/write loop.
type Server struct {
	Handler Handler

	// StoreDir, if set, is advertised in the startup message (see
	// Response.StoreDir). Leave it empty unless the peer is on the same
	// machine and could make use of it.
	StoreDir string

	// ReadOnly makes the server advertise only "get" and "close", and
	// reject any "put" it receives anyway. The go command already treats a
	// server without "put" as a read-only cache; cacheserver uses this for
	// mTLS clients whose certificate only grants read access.
	ReadOnly bool

	// MaxBodySize, if > 0, is the largest "put" body the server will
	// accept. A larger declared size ends the session with an error rather
	// than buffering the body: the body line can't be skipped without
	// reading it, so there's no way to reject just that one request.
	MaxBodySize int64

	in    *bufio.Reader
	out   io.Writer
	outMu sync.Mutex
	// writeErr is the first error writing to out. The peer may have seen
	// half a response, so nothing more is written after it.
	writeErr error
}

// NewServer wires a Server to the given transport. In production, in and
// out are os.Stdin and os.Stdout.
func NewServer(in io.Reader, out io.Writer, h Handler) *Server {
	return &Server{
		Handler: h,
		in:      bufio.NewReaderSize(in, 1<<20),
		out:     out,
	}
}

// Run announces this program's capabilities, then services requests until
// stdin closes or a "close" request is handled.
//
// Requests are read in order but handled concurrently, and each response is
// written as soon as it's ready, so one slow request (a "get" that has to
// go over the network, say) doesn't hold up the others. Response.ID ties
// each reply to its request. A peer that needs one request to see the
// effect of another must wait for the first one's response, which the go
// command does. Run returns only once every request it read is finished.
func (s *Server) Run() error {
	known := []Cmd{CmdGet, CmdPut, CmdClose}
	if s.ReadOnly {
		known = []Cmd{CmdGet, CmdClose}
	}
	startup := &Response{ID: 0, KnownCommands: known, Version: ProtocolVersion, StoreDir: s.StoreDir}
	if err := s.writeResponse(startup); err != nil {
		return fmt.Errorf("writing startup response: %w", err)
	}

	var inFlight sync.WaitGroup
	gets := make(chan struct{}, maxConcurrentGets)
	puts := make(chan struct{}, maxConcurrentPuts)
	dispatch := func(slots chan struct{}, req *Request) {
		slots <- struct{}{}
		inFlight.Add(1)
		go func() {
			defer inFlight.Done()
			defer func() { <-slots }()
			s.handle(req)
		}()
	}
	// finish waits for requests in progress, then reports the first response
	// that couldn't be written, if any, in preference to err: a dead peer
	// usually shows up as both.
	finish := func(err error) error {
		inFlight.Wait()
		if werr := s.writeError(); werr != nil {
			return fmt.Errorf("writing response: %w", werr)
		}
		return err
	}

	for {
		if s.writeError() != nil {
			return finish(nil)
		}
		req, err := s.readRequest()
		if err == io.EOF {
			return finish(nil)
		}
		if err != nil {
			return finish(fmt.Errorf("reading request: %w", err))
		}

		switch {
		case req.Command == CmdGet:
			dispatch(gets, req)
		case req.Command == CmdPut && req.BodySize <= maxConcurrentPutSize:
			dispatch(puts, req)
		case req.Command == CmdClose:
			if err := finish(nil); err != nil {
				return err
			}
			return s.writeResponse(&Response{ID: req.ID}) // ack, then exit per protocol
		default:
			s.handle(req)
		}
	}
}

// Limits on how many requests one Server handles at once. The body of a
// "put" is in memory by the time it's dispatched, so there are fewer of
// those, and one larger than maxConcurrentPutSize is finished before the
// next request is read.
const (
	maxConcurrentGets    = 64
	maxConcurrentPuts    = 8
	maxConcurrentPutSize = 16 << 20
)

// handle answers one "get" or "put", or rejects an unsupported command. A
// failure to write the response ends the session -- see writeResponse.
func (s *Server) handle(req *Request) {
	resp := &Response{ID: req.ID}
	var err error
	switch req.Command {
	case CmdGet:
		err = s.Handler.Get(req, resp)
	case CmdPut:
		if s.ReadOnly {
			err = errors.New("put rejected: this connection is read-only")
		} else if err = req.decodeBody(); err == nil {
			err = s.Handler.Put(req, resp)
		}
	default:
		err = fmt.Errorf("unsupported command %q", req.Command)
	}
	if err != nil {
		resp.Err = err.Error()
	}
	s.writeResponse(resp) // recorded in s.writeErr
}

// decodeBody sets req.Body from the raw bytes readRequest left, if any. It's
// separate so that decompressing happens off the read loop, and so that a
// body that won't decode fails only its own request.
func (req *Request) decodeBody() error {
	if req.wire == nil {
		return nil
	}
	body, err := decodeWire(req.BodyEncoding, req.wire, req.BodySize)
	if err != nil {
		return err
	}
	req.Body = bytes.NewReader(body)
	if req.BodyEncoding == EncodingFlate {
		req.Compressed = req.wire
	}
	return nil
}

func (s *Server) writeError() error {
	s.outMu.Lock()
	defer s.outMu.Unlock()
	return s.writeErr
}

// readRequest reads one JSON request line, and for a "put" with a nonzero
// body size, the body that immediately follows it: a base64 line from the go
// command, or raw bytes from another buildcache process, which are left in
// req.wire for handle to decode if they're compressed.
func (s *Server) readRequest() (*Request, error) {
	line, err := s.readLine()
	if err != nil {
		return nil, err
	}

	var req Request
	if jsonErr := json.Unmarshal(line, &req); jsonErr != nil {
		return nil, fmt.Errorf("decoding request line: %w", jsonErr)
	}

	if req.Command == CmdPut {
		if req.BodySize < 0 {
			return nil, fmt.Errorf("put request %d: negative BodySize %d", req.ID, req.BodySize)
		}
		if s.MaxBodySize > 0 && req.BodySize > s.MaxBodySize {
			return nil, fmt.Errorf("put request %d: BodySize %d exceeds the %d-byte limit", req.ID, req.BodySize, s.MaxBodySize)
		}
		if req.BodySize == 0 {
			// No body line follows for a zero-byte body (see readLine's doc
			// comment), but the body is still a legitimate empty object,
			// not a missing one -- give Store.Put a valid empty io.Reader
			// rather than leaving req.Body nil.
			req.Body = bytes.NewReader(nil)
		} else if req.BodyEncoding == "" {
			body, err := decodeBodyLine(s.in, req.BodySize)
			if err != nil {
				return nil, err
			}
			req.Body = body
		} else {
			if s.MaxBodySize > 0 && req.WireSize > s.MaxBodySize {
				return nil, fmt.Errorf("put request %d: WireSize %d exceeds the %d-byte limit", req.ID, req.WireSize, s.MaxBodySize)
			}
			wire, err := readWire(s.in, req.WireSize)
			if err != nil {
				return nil, err
			}
			req.wire = wire
		}
	}

	return &req, nil
}

// readLine reads the next non-blank line from the input stream. The go
// command's ProgCache writes an extra unconditional "\n" after every
// request's JSON line, on top of the one json.Encoder.Encode already
// appends (see cmd/go/internal/cache/prog.go's writeToChild). That leaves a
// blank line between every request -- and, for a "put", between the request
// and its body line too -- which is protocol noise to skip, not a signal
// that the stream has ended. See readNonBlankLine for the actual skipping
// logic, shared with Client since Client talks to a Server too.
func (s *Server) readLine() ([]byte, error) {
	return readNonBlankLine(s.in, maxControlLine)
}

// writeResponse writes resp's JSON line and, if resp.BodyInline is true (see
// Response.Body's doc comment), the inline body immediately after it
// -- both under the same lock, so a concurrent writeResponse from another
// goroutine can never interleave its own line in between the two. The body
// is streamed rather than encoded into memory first; if resp.Body is an
// io.Closer (cas.InlineGetBodies hands over an open file), it's closed once
// written.
//
// A body that turns out to be unusable before anything is written (wrong
// size, unreadable) is reported to the peer as an error response for that
// one request instead of ending the whole session. A failed write does end
// it: out is closed if it can be, which also stops Run from waiting for
// more requests on a connection that can't be answered.
func (s *Server) writeResponse(resp *Response) error {
	if c, ok := resp.Body.(io.Closer); ok {
		defer c.Close()
	}
	var body io.Reader
	if resp.BodyInline {
		if resp.BodyEncoding == "" {
			resp.BodyEncoding, resp.WireSize = EncodingRaw, resp.BodySize
		}
		b, err := checkBody(resp.Body, resp.WireSize)
		if err != nil {
			resp = &Response{ID: resp.ID, Err: fmt.Sprintf("encoding response body: %v", err)}
		} else {
			body = b
		}
	}

	s.outMu.Lock()
	defer s.outMu.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	if err := s.writeLocked(resp, body); err != nil {
		s.writeErr = err
		if c, ok := s.out.(io.Closer); ok {
			c.Close()
		}
		return err
	}
	return nil
}

func (s *Server) writeLocked(resp *Response, body io.Reader) error {
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if body == nil {
		_, err := s.out.Write(b)
		return err
	}

	bw := bufio.NewWriterSize(s.out, 64<<10)
	if _, err := bw.Write(b); err != nil {
		return err
	}
	if err := writeWire(bw, body, resp.WireSize); err != nil {
		return fmt.Errorf("writing response body: %w", err)
	}
	return bw.Flush()
}
