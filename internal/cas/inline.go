package cas

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/prasadekke/buildcache/internal/protocol"
)

// InlineGetBodies wraps h so every "get" hit's response carries the
// object's bytes inline (Response.Body/BodySize), not just DiskPath.
//
// DiskPath is only meaningful to a caller on the same machine as h's
// Store. That's guaranteed for the go-command-facing leg (a GOCACHEPROG
// subprocess is always local) and for cacheprog talking to cacheserver
// over a same-machine Unix socket, but not once cacheserver is reachable
// over the network: a remote cacheprog can't open a path on cacheserver's
// filesystem. cacheserver should wrap its handler with InlineGetBodies for
// exactly those connections -- see internal/cas/remote.Store, which reads
// Body when present and materializes a local copy instead of trusting
// DiskPath verbatim. Wrapping the same-machine Unix-socket handler with
// this too would just be wasted I/O (an extra read-and-resend of bytes
// that were already directly readable), so it should stay conditional on
// transport, not applied unconditionally.
//
// Bodies a client uploads compressed are also kept that way, in a file next
// to the original named with CompressedSuffix, and later "get"s are answered
// from it. Compressing happens once, on the machine that built the object;
// the server never compresses, however many clients read it. Decompressing
// is left to the client too, which checks the result against OutputID.
func InlineGetBodies(h protocol.Handler) protocol.Handler {
	return &inlineHandler{h: h}
}

type inlineHandler struct {
	h protocol.Handler
}

func (w *inlineHandler) Get(req *protocol.Request, resp *protocol.Response) error {
	if err := w.h.Get(req, resp); err != nil {
		return err
	}
	if resp.Miss || resp.DiskPath == "" {
		return nil
	}

	// Hand over the open file rather than its contents: protocol.Server
	// streams it onto the wire and closes it, so a large object never has
	// to sit in memory whole. The size comes from the open file itself, not
	// resp.Size, so it always matches exactly what will be streamed even
	// if the path is replaced by a concurrent Put in the meantime.
	f, err := os.Open(resp.DiskPath)
	if err != nil {
		return fmt.Errorf("opening %s to inline in response: %w", resp.DiskPath, err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("stat %s to inline in response: %w", resp.DiskPath, err)
	}
	resp.BodyInline = true
	resp.BodySize = fi.Size()
	resp.Body = f

	if zf, err := os.Open(resp.DiskPath + CompressedSuffix); err == nil {
		zfi, err := zf.Stat()
		if err != nil {
			zf.Close()
			return nil // the original will do
		}
		f.Close()
		resp.Body = zf
		resp.BodyEncoding = protocol.EncodingFlate
		resp.WireSize = zfi.Size()
	}
	return nil
}

func (w *inlineHandler) Put(req *protocol.Request, resp *protocol.Response) error {
	if err := w.h.Put(req, resp); err != nil {
		return err
	}
	if req.Compressed != nil && resp.DiskPath != "" {
		// Best effort: without it, gets just send the original.
		_ = writeCompressed(resp.DiskPath, req.Compressed)
	}
	return nil
}

// CompressedSuffix is added to an object's DiskPath to name its compressed
// copy. disk.Store.Evict removes the two together.
const CompressedSuffix = ".flate"

// writeCompressed writes the compressed copy of the object at diskPath,
// through a temp file so a concurrent Get never sees part of one. The temp
// name marks it for disk.Store.Evict to clean up if we die in between.
func writeCompressed(diskPath string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(diskPath), TempPrefix+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), diskPath+CompressedSuffix)
}

// TempPrefix starts the name of every file still being written in a store.
const TempPrefix = ".tmp-"
