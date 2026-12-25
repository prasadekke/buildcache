package protocol

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Bodies travel in one of two framings. The go command sends a "put" body as
// a base64 JSON string on its own line, with no BodyEncoding set (see
// decodeBodyLine). Two buildcache processes instead set BodyEncoding, and
// send exactly WireSize raw bytes right after the JSON line's newline: a
// third smaller than base64, and nothing to scan or escape.
const (
	// EncodingRaw: the bytes are the body itself, and WireSize == BodySize.
	EncodingRaw = "raw"
	// EncodingFlate: the bytes are the body compressed with DEFLATE.
	EncodingFlate = "flate"
)

const (
	// Bodies outside these sizes aren't worth compressing, or are too large
	// to hold in memory twice.
	minCompressSize = 1 << 10
	maxCompressSize = 64 << 20

	// maxFlateRatio is a bit over the most DEFLATE can shrink anything
	// (1032:1). A body claiming more than that is corrupt or hostile.
	maxFlateRatio = 1100
)

var flateWriters = sync.Pool{New: func() any {
	w, _ := flate.NewWriter(nil, flate.BestSpeed) // errs only on a bad level
	return w
}}

var flateReaders = sync.Pool{New: func() any { return flate.NewReader(bytes.NewReader(nil)) }}

// compress returns data compressed, or nil if that doesn't save at least an
// eighth of its size: undoing it costs every reader time.
func compress(data []byte) []byte {
	var buf bytes.Buffer
	buf.Grow(len(data) / 2)
	w := flateWriters.Get().(*flate.Writer)
	defer flateWriters.Put(w)
	w.Reset(&buf)
	if _, err := w.Write(data); err != nil {
		return nil
	}
	if err := w.Close(); err != nil {
		return nil
	}
	if buf.Len() > len(data)-len(data)/8 {
		return nil
	}
	return buf.Bytes()
}

// decodeWire turns a body's wire bytes back into the size bytes it stands for.
func decodeWire(encoding string, wire []byte, size int64) ([]byte, error) {
	switch encoding {
	case EncodingRaw:
		if int64(len(wire)) != size {
			return nil, fmt.Errorf("body size mismatch: got %d bytes, want %d", len(wire), size)
		}
		return wire, nil
	case EncodingFlate:
		if size < 0 || size > int64(len(wire))*maxFlateRatio {
			return nil, fmt.Errorf("compressed body of %d bytes can't hold the declared %d", len(wire), size)
		}
		r := flateReaders.Get().(io.ReadCloser)
		defer flateReaders.Put(r)
		if err := r.(flate.Resetter).Reset(bytes.NewReader(wire), nil); err != nil {
			return nil, err
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, fmt.Errorf("decompressing body: %w", err)
		}
		if n, err := io.ReadFull(r, make([]byte, 1)); n != 0 || err != io.EOF {
			return nil, errors.New("decompressing body: more data than its declared size")
		}
		return body, nil
	default:
		return nil, fmt.Errorf("unknown body encoding %q", encoding)
	}
}

// readWire reads exactly n raw bytes. Memory is only committed as data
// arrives beyond the first few MiB, so a peer can't claim it by lying.
func readWire(r io.Reader, n int64) ([]byte, error) {
	if n < 0 {
		return nil, fmt.Errorf("negative wire size %d", n)
	}
	const trusted = 4 << 20
	if n <= trusted {
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, fmt.Errorf("reading body: %w", noEOF(err))
		}
		return buf, nil
	}
	var buf bytes.Buffer
	buf.Grow(trusted)
	if _, err := io.CopyN(&buf, r, n); err != nil {
		return nil, fmt.Errorf("reading body: %w", noEOF(err))
	}
	return buf.Bytes(), nil
}

// noEOF keeps a stream that ends inside a body from looking like one that
// ended cleanly between messages.
func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// writeWire copies exactly n bytes of body to w. Callers should run body
// through checkBody first; a short body here leaves the connection desynced.
func writeWire(w io.Writer, body io.Reader, n int64) error {
	if copied, err := io.CopyN(w, body, n); err != nil {
		if err == io.EOF {
			return fmt.Errorf("body size mismatch: read %d bytes, want %d", copied, n)
		}
		return err
	}
	return nil
}
