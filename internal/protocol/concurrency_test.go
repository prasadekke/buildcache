package protocol

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/prasadekke/buildcache/internal/idleconn"
)

// TestConcurrentGetsOverlap checks both ends at once: the handler only
// answers once n gets are inside it together, which never happens if either
// Client or Server handles one request at a time.
func TestConcurrentGetsOverlap(t *testing.T) {
	const n = 20
	var arrived sync.WaitGroup
	arrived.Add(n)
	h := &fakeHandler{getFunc: func(req *Request, resp *Response) error {
		arrived.Done()
		arrived.Wait()
		resp.OutputID = req.ActionID // so each caller can tell it got its own answer
		return nil
	}}
	client, wait := newClientServerPair(t, h)

	errs := make(chan error, n)
	for i := range n {
		go func() {
			id := []byte(fmt.Sprintf("action-%d", i))
			resp, err := client.Get(id)
			if err == nil && !bytes.Equal(resp.OutputID, id) {
				err = fmt.Errorf("get %s was given the response for %s", id, resp.OutputID)
			}
			errs <- err
		}()
	}
	for range n {
		select {
		case err := <-errs:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("gets are not running concurrently")
		}
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := wait(); err != nil {
		t.Fatalf("Server.Run: %v", err)
	}
}

// TestServer_CloseWaitsForRequestsInProgress: once close is acknowledged the
// peer may stop reading, so every other answer has to come first.
func TestServer_CloseWaitsForRequestsInProgress(t *testing.T) {
	h := &fakeHandler{getFunc: func(_ *Request, resp *Response) error {
		time.Sleep(50 * time.Millisecond)
		resp.Miss = true
		return nil
	}}
	var in, out bytes.Buffer
	in.Write(encodeLikeGoCommand(t, Request{ID: 1, Command: CmdGet, ActionID: []byte("a")}))
	in.Write(encodeLikeGoCommand(t, Request{ID: 2, Command: CmdClose}))
	if err := NewServer(&in, &out, h).Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	get, ack := bytes.Index(out.Bytes(), []byte(`"ID":1`)), bytes.Index(out.Bytes(), []byte(`"ID":2`))
	if get < 0 || ack < get {
		t.Errorf("want the get answered before the close is acknowledged, got:\n%s", out.String())
	}
}

// TestClient_FailureReachesEveryCall: when the connection dies, every call
// waiting on it must return, not just one.
func TestClient_FailureReachesEveryCall(t *testing.T) {
	const n = 10
	serverConn, clientConn := net.Pipe()
	var arrived sync.WaitGroup
	arrived.Add(n)
	release := make(chan struct{})
	defer close(release)
	h := &fakeHandler{getFunc: func(*Request, *Response) error {
		arrived.Done()
		<-release
		return errors.New("too late")
	}}
	go NewServer(serverConn, serverConn, h).Run()
	client, err := NewClient(clientConn)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	errs := make(chan error, n)
	for range n {
		go func() {
			_, err := client.Get([]byte("x"))
			errs <- err
		}()
	}
	arrived.Wait()
	serverConn.Close()
	for range n {
		select {
		case err := <-errs:
			if err == nil {
				t.Error("Get succeeded on a dead connection")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a Get is still waiting on a dead connection")
		}
	}
}

// TestClient_TimeoutOnlyWhileWaiting: neither a quiet spell between requests
// nor an upload that's slow but still moving may trip the inactivity timeout.
func TestClient_TimeoutOnlyWhileWaiting(t *testing.T) {
	const timeout = 250 * time.Millisecond
	serverConn, clientConn := net.Pipe()
	go NewServer(&slowReader{r: serverConn, delay: timeout / 5}, serverConn, &fakeHandler{}).Run()
	client, err := NewClient(idleconn.Wrap(clientConn, timeout))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	time.Sleep(2 * timeout)
	if _, err := client.Get([]byte("x")); err != nil {
		t.Fatalf("Get after a quiet spell: %v", err)
	}
	body := make([]byte, 700<<10) // about 15 slow reads once encoded
	start := time.Now()
	if _, err := client.Put([]byte("x"), []byte("y"), bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatalf("slow Put: %v", err)
	}
	if took := time.Since(start); took < 2*timeout {
		t.Fatalf("Put took only %v, too fast to test anything", took)
	}
}

type slowReader struct {
	r     io.Reader
	delay time.Duration
}

func (s *slowReader) Read(p []byte) (int, error) {
	time.Sleep(s.delay)
	return s.r.Read(p[:min(len(p), 64<<10)])
}
