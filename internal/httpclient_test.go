package internal

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/soypat/lneto/http/httpraw"
)

// reply is what rawServer answers one request with.
type reply struct {
	resp  string
	close bool   // Close the connection after writing resp.
	wire  []byte // resp, converted once so serving it allocates nothing.
}

// rawServer answers requests with scripted replies, written verbatim so a
// test controls every byte of framing. It reads each request's header and
// Content-Length body, and keeps them unless discard is set.
type rawServer struct {
	ln      net.Listener
	replies []reply
	discard bool

	mu      sync.Mutex
	next    int
	reqs    [][]byte
	accepts atomic.Int32
}

func newRawServer(t testing.TB, replies ...reply) *rawServer {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	for i := range replies {
		replies[i].wire = []byte(replies[i].resp)
	}
	s := &rawServer{ln: ln, replies: replies}
	t.Cleanup(func() { ln.Close() })
	go s.serve()
	return s
}

func (s *rawServer) origin() string { return "http://" + s.ln.Addr().String() }

func (s *rawServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.accepts.Add(1)
		go s.serveConn(conn)
	}
}

func (s *rawServer) serveConn(conn net.Conn) {
	defer conn.Close()
	buf := make([]byte, 64<<10)
	n := 0
	for {
		end := -1
		for end < 0 {
			if end = bytes.Index(buf[:n], []byte("\r\n\r\n")); end >= 0 {
				break
			}
			m, err := conn.Read(buf[n:])
			if err != nil {
				return
			}
			n += m
		}
		end += 4
		var length int
		// The client writes the field as staged, so an exact match finds it
		// without allocating a lowered copy.
		if i := bytes.Index(buf[:end], []byte("Content-Length: ")); i >= 0 {
			j := i + len("Content-Length: ")
			k := j + bytes.IndexByte(buf[j:end], '\r')
			length, _ = strconv.Atoi(string(buf[j:k]))
		}
		var req []byte
		if !s.discard {
			req = append(req, buf[:end]...)
		}
		// Read the body through buf, which it may outgrow.
		have := min(n-end, length)
		if !s.discard {
			req = append(req, buf[end:end+have]...)
		}
		rest := copy(buf, buf[end+have:n])
		for have < length {
			m, err := conn.Read(buf[rest:min(len(buf), rest+length-have)])
			if err != nil {
				return
			}
			if !s.discard {
				req = append(req, buf[rest:rest+m]...)
			}
			have += m
		}
		n = rest
		s.mu.Lock()
		r := s.replies[min(s.next, len(s.replies)-1)]
		s.next++
		if !s.discard {
			s.reqs = append(s.reqs, req)
		}
		s.mu.Unlock()
		if _, err := conn.Write(r.wire); err != nil || r.close {
			return
		}
	}
}

func (s *rawServer) requests() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reqs
}

func newClient(t testing.TB, origin string, bufSize int) *HTTPClient {
	t.Helper()
	c := new(HTTPClient)
	c.Configure(HTTPClientConfig{RawBuf: make([]byte, bufSize), NumHeaderKVCap: 16, DialTimeout: 5 * time.Second})
	if err := c.SetOrigin(origin); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// oneByteRW splits every read and write at a byte, so framing is exercised
// at every boundary a server could put between segments.
type oneByteRW struct{ rw io.ReadWriter }

func (o oneByteRW) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return o.rw.Read(p)
}

func (o oneByteRW) Write(p []byte) (int, error) { return o.rw.Write(p) }

func do(t testing.TB, c *HTTPClient, method, target string, body []byte) (int, string) {
	t.Helper()
	c.NewRequest(method, target)
	status, err := c.Do(context.Background(), body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	got, err := c.AppendBody(nil, 1<<20)
	if err != nil {
		t.Fatalf("%s %s body: %v", method, target, err)
	}
	return status, string(got)
}

// TestHTTPClientFraming verifies every way a response body can be framed is
// read to exactly its end, whether it arrives whole or a byte at a time.
func TestHTTPClientFraming(t *testing.T) {
	for _, tc := range []struct {
		name     string
		method   string
		resp     reply
		status   int
		body     string
		header   string // Value of X-Test.
		reusable bool   // The connection carries the next request.
	}{
		{name: "length", resp: reply{resp: "HTTP/1.1 200 OK\r\nX-Test: a\r\nContent-Length: 5\r\n\r\nhello"},
			status: 200, body: "hello", header: "a", reusable: true},
		{name: "empty length", resp: reply{resp: "HTTP/1.1 201 Created\r\nContent-Length: 0\r\n\r\n"},
			status: 201, reusable: true},
		{name: "chunked", resp: reply{resp: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nx-test: b\r\n\r\n" +
			"5;ext=1\r\nhello\r\nA\r\n, world!!!\r\n0\r\nTrailer-Field: x\r\n\r\n"},
			status: 200, body: "hello, world!!!", header: "b", reusable: true},
		{name: "chunked uppercase", resp: reply{resp: "HTTP/1.1 200 OK\r\nTransfer-Encoding: CHUNKED\r\n\r\n" +
			"3\r\nabc\r\n0\r\n\r\n"},
			status: 200, body: "abc", reusable: true},
		{name: "close delimited", resp: reply{resp: "HTTP/1.1 200 OK\r\n\r\nuntil close", close: true},
			status: 200, body: "until close"},
		{name: "http/1.0", resp: reply{resp: "HTTP/1.0 200 OK\r\nContent-Length: 2\r\n\r\nok"},
			status: 200, body: "ok"},
		{name: "connection close", resp: reply{resp: "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 2\r\n\r\nok"},
			status: 200, body: "ok"},
		{name: "no content", resp: reply{resp: "HTTP/1.1 204 No Content\r\n\r\n"},
			status: 204, reusable: true},
		{name: "interim", resp: reply{resp: "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 103 Early Hints\r\nLink: x\r\n\r\n" +
			"HTTP/1.1 200 OK\r\nX-Test: c\r\nContent-Length: 3\r\n\r\nfin"},
			status: 200, body: "fin", header: "c", reusable: true},
		{name: "head", method: "HEAD", resp: reply{resp: "HTTP/1.1 200 OK\r\nContent-Length: 99\r\n\r\n"},
			status: 200, reusable: true},
		{name: "not found", resp: reply{resp: "HTTP/1.1 404 Not Found\r\nContent-Length: 4\r\n\r\nnope"},
			status: 404, body: "nope", reusable: true},
	} {
		for _, split := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/split=%v", tc.name, split), func(t *testing.T) {
				next := reply{resp: "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nnext"}
				srv := newRawServer(t, tc.resp, next)
				c := newClient(t, srv.origin(), 1024)
				if split {
					c.testRW = func(rw io.ReadWriter) io.ReadWriter { return oneByteRW{rw} }
				}
				method := tc.method
				if method == "" {
					method = "GET"
				}
				status, body := do(t, c, method, "/x", nil)
				if status != tc.status || body != tc.body {
					t.Errorf("got %d %q, want %d %q", status, body, tc.status, tc.body)
				}
				if got := string(c.ResponseHeader("x-test")); got != tc.header {
					t.Errorf("X-Test = %q, want %q", got, tc.header)
				}
				if _, body := do(t, c, "GET", "/next", nil); body != "next" {
					t.Errorf("next body %q", body)
				}
				want := int32(2)
				if tc.reusable {
					want = 1
				}
				if got := srv.accepts.Load(); got != want {
					t.Errorf("%d connections for two requests, want %d", got, want)
				}
			})
		}
	}
}

// TestHTTPClientRequest verifies what the server receives: the request line,
// Host, staged fields and a body, small or larger than the buffer.
func TestHTTPClientRequest(t *testing.T) {
	ok := reply{resp: "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"}
	srv := newRawServer(t, ok)
	c := newClient(t, srv.origin(), 512)
	small := []byte(`{"a":1}`)
	large := bytes.Repeat([]byte("0123456789"), 150_000)
	for _, body := range [][]byte{small, large, nil} {
		c.NewRequest("POST", "/upload?x=1")
		if !c.SetHeader("Authorization", "Bearer key") || !c.SetHeader("Content-Type", "application/json") {
			t.Fatal("header did not fit")
		}
		if _, err := c.Do(context.Background(), body); err != nil {
			t.Fatal(err)
		}
		if _, err := c.AppendBody(nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	reqs := srv.requests()
	if len(reqs) != 3 || srv.accepts.Load() != 1 {
		t.Fatalf("%d requests over %d connections", len(reqs), srv.accepts.Load())
	}
	host := strings.TrimPrefix(srv.origin(), "http://")
	for i, body := range [][]byte{small, large, nil} {
		head, got, _ := bytes.Cut(reqs[i], []byte("\r\n\r\n"))
		for _, want := range []string{"POST /upload?x=1 HTTP/1.1\r\n", "Host: " + host + "\r\n", "Authorization: Bearer key"} {
			if !bytes.Contains(head, []byte(want)) {
				t.Errorf("request %d lacks %q:\n%s", i, want, head)
			}
		}
		if hasLength := bytes.Contains(head, []byte("Content-Length: ")); hasLength != (body != nil) {
			t.Errorf("request %d: Content-Length present %v, body %v", i, hasLength, body != nil)
		}
		if !bytes.Equal(got, body) {
			t.Errorf("request %d: server got %d body bytes, want %d", i, len(got), len(body))
		}
	}
}

// TestHTTPClientRetry verifies a request over a kept-alive connection the
// server has closed is sent again over a new one, once.
func TestHTTPClientRetry(t *testing.T) {
	// The server keeps the connection alive by the protocol, then closes it:
	// what an idle timeout does.
	srv := newRawServer(t,
		reply{resp: "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\na", close: true},
		reply{resp: "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\nb"})
	c := newClient(t, srv.origin(), 512)
	if _, body := do(t, c, "POST", "/", []byte("one")); body != "a" {
		t.Fatal(body)
	}
	time.Sleep(10 * time.Millisecond) // Let the close arrive.
	if _, body := do(t, c, "POST", "/", []byte("two")); body != "b" {
		t.Fatal(body)
	}
	if n := len(srv.requests()); n != 2 || srv.accepts.Load() != 2 {
		t.Errorf("%d requests over %d connections, want 2 over 2", n, srv.accepts.Load())
	}

	// A fresh connection that breaks is not retried.
	srv = newRawServer(t, reply{resp: "", close: true})
	c = newClient(t, srv.origin(), 512)
	c.NewRequest("GET", "/")
	if _, err := c.Do(context.Background(), nil); err == nil {
		t.Fatal("no error from a server that closes without answering")
	}
	if n := srv.accepts.Load(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

// TestHTTPClientErrors verifies malformed and oversized exchanges fail with
// the error that names the problem.
func TestHTTPClientErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		resp    string
		limit   int
		doErr   error
		bodyErr error
	}{
		{name: "header too large", resp: "HTTP/1.1 200 OK\r\nX-Big: " + strings.Repeat("x", 600) + "\r\n\r\n", doErr: ErrHeaderTooLarge},
		{name: "bad status", resp: "HTTP/1.1 099 Odd\r\nContent-Length: 0\r\n\r\n", doErr: errBadStatus},
		{name: "bad length", resp: "HTTP/1.1 200 OK\r\nContent-Length: -3\r\n\r\n", doErr: errBadLength},
		{name: "truncated", resp: "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nshort", bodyErr: io.ErrUnexpectedEOF},
		{name: "truncated header", resp: "HTTP/1.1 200 OK\r\nContent-Len", doErr: io.ErrUnexpectedEOF},
		{name: "bad chunk size", resp: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n", bodyErr: errBadChunk},
		{name: "bad chunk end", resp: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\nabX\r\n0\r\n\r\n", bodyErr: errBadChunk},
		{name: "chunk line too long", resp: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n1;" + strings.Repeat("e", 600), bodyErr: errChunkLine},
		{name: "over limit", resp: "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\n123456", limit: 5, bodyErr: ErrBodyTooLarge},
		{name: "at limit", resp: "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\n12345", limit: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newRawServer(t, reply{resp: tc.resp, close: true})
			c := newClient(t, srv.origin(), 512)
			c.NewRequest("GET", "/")
			_, err := c.Do(context.Background(), nil)
			if !errors.Is(err, tc.doErr) {
				t.Fatalf("Do: %v, want %v", err, tc.doErr)
			} else if err != nil {
				return
			}
			limit := tc.limit
			if limit == 0 {
				limit = 1 << 20
			}
			if _, err := c.AppendBody(nil, limit); !errors.Is(err, tc.bodyErr) {
				t.Errorf("AppendBody: %v, want %v", err, tc.bodyErr)
			}
			if tc.bodyErr != nil {
				if _, err := c.Read(make([]byte, 1)); !errors.Is(err, tc.bodyErr) {
					t.Errorf("Read after failure: %v, want %v again", err, tc.bodyErr)
				}
			}
		})
	}

	// A request header that does not fit its part of the buffer.
	c := newClient(t, "http://127.0.0.1:1", 256)
	c.NewRequest("GET", "/"+strings.Repeat("p", 200))
	if _, err := c.Do(context.Background(), nil); err != ErrRequestTooLarge {
		t.Errorf("long target: %v, want ErrRequestTooLarge", err)
	}
	c.NewRequest("GET", "/")
	if _, err := c.Do(context.Background(), nil); err == nil {
		t.Error("dialing a closed port succeeded")
	}
}

func TestSetOrigin(t *testing.T) {
	for _, tc := range []struct {
		origin           string
		host, hostHeader string
		port             uint16
		tls, ok          bool
	}{
		{origin: "https://api.membrowse.com", host: "api.membrowse.com", hostHeader: "api.membrowse.com", port: 443, tls: true, ok: true},
		{origin: "https://api.membrowse.com/", host: "api.membrowse.com", hostHeader: "api.membrowse.com", port: 443, tls: true, ok: true},
		{origin: "http://localhost:8080", host: "localhost", hostHeader: "localhost:8080", port: 8080, ok: true},
		{origin: "http://[::1]:8080", host: "::1", hostHeader: "[::1]:8080", port: 8080, ok: true},
		{origin: "ftp://x"},
		{origin: "https://x/path"},
		{origin: "https://x?q=1"},
		{origin: "http://x:0"},
		{origin: "http://x:99999"},
		{origin: "http://"},
	} {
		var c HTTPClient
		c.Configure(HTTPClientConfig{RawBuf: make([]byte, 256), NumHeaderKVCap: 4})
		err := c.SetOrigin(tc.origin)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.origin, err)
			continue
		}
		if tc.ok && (c.host != tc.host || c.hostHeader != tc.hostHeader || c.port != tc.port || c.useTLS != tc.tls) {
			t.Errorf("%s: host %q header %q port %d tls %v", tc.origin, c.host, c.hostHeader, c.port, c.useTLS)
		}
	}
}

// TestHTTPClientResolve verifies a host name is looked up and its addresses
// tried in turn: localhost may resolve to ::1 first, where nothing listens.
func TestHTTPClientResolve(t *testing.T) {
	srv := newRawServer(t, reply{resp: "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"})
	_, port, _ := net.SplitHostPort(srv.ln.Addr().String())
	c := newClient(t, "http://localhost:"+port, 512)
	if _, body := do(t, c, "GET", "/", nil); body != "ok" {
		t.Errorf("body %q", body)
	}
}

// TestHTTPClientTLS runs requests against net/http over TLS, which also
// checks the framing a real server chooses: chunked for a streamed body.
func TestHTTPClientTLS(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Got", strconv.Itoa(len(body)))
		if r.URL.Path == "/stream" {
			for i := range 3 {
				fmt.Fprintf(w, "part%d;", i)
				w.(http.Flusher).Flush()
			}
			return
		}
		w.Write([]byte(r.Method + " " + r.URL.RequestURI()))
	}))
	// The untrusted client below fails its handshake on purpose.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	var c HTTPClient
	c.Configure(HTTPClientConfig{RawBuf: make([]byte, 4096), NumHeaderKVCap: 16, TLS: &tls.Config{RootCAs: roots}})
	if err := c.SetOrigin(srv.URL); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct {
		method, target string
		body           []byte
		want           string
		chunked        bool
	}{
		{"GET", "/summary?commit=abc", nil, "GET /summary?commit=abc", false},
		{"POST", "/upload", bytes.Repeat([]byte("x"), 100_000), "POST /upload", false},
		{"GET", "/stream", nil, "part0;part1;part2;", true},
	} {
		c.NewRequest(tc.method, tc.target)
		status, err := c.Do(ctx, tc.body)
		if err != nil || status != 200 {
			t.Fatalf("%s %s: %d %v", tc.method, tc.target, status, err)
		}
		if got := string(c.ResponseHeader("X-Got")); got != strconv.Itoa(len(tc.body)) {
			t.Errorf("server read %s body bytes, want %d", got, len(tc.body))
		}
		if chunked := c.ResponseHeader("Transfer-Encoding") != nil; chunked != tc.chunked {
			t.Errorf("%s: chunked %v, want %v", tc.target, chunked, tc.chunked)
		}
		body, err := c.AppendBody(nil, 1<<20)
		if err != nil || string(body) != tc.want {
			t.Errorf("%s: body %q, %v; want %q", tc.target, body, err, tc.want)
		}
	}

	// A server whose certificate the roots do not vouch for is refused.
	var bad HTTPClient
	bad.Configure(HTTPClientConfig{RawBuf: make([]byte, 4096), NumHeaderKVCap: 16})
	bad.SetOrigin(srv.URL)
	bad.NewRequest("GET", "/")
	var verr *tls.CertificateVerificationError
	if _, err := bad.Do(ctx, nil); !errors.As(err, &verr) {
		t.Errorf("untrusted certificate: %v", err)
	}
}

// TestHTTPClientAllocs verifies a request and its response over a kept-alive
// connection allocate nothing.
func TestHTTPClientAllocs(t *testing.T) {
	srv := newRawServer(t, reply{resp: "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n{\"ok\":true}"})
	srv.discard = true
	c := newClient(t, srv.origin(), 1024)
	body := []byte(`{"metadata":{}}`)
	dst := make([]byte, 0, 64)
	ctx := context.Background()
	run := func() {
		c.NewRequest("POST", "/metrics")
		c.SetHeader("Authorization", "Bearer key")
		c.SetHeader("Content-Type", "application/json")
		if _, err := c.Do(ctx, body); err != nil {
			t.Fatal(err)
		}
		var err error
		if dst, err = c.AppendBody(dst[:0], 64); err != nil || string(dst) != `{"ok":true}` {
			t.Fatalf("%q %v", dst, err)
		}
	}
	run()
	if n := testing.AllocsPerRun(50, run); n != 0 {
		t.Errorf("%v allocations per request, want 0", n)
	}
	if srv.accepts.Load() != 1 {
		t.Errorf("%d connections", srv.accepts.Load())
	}
}

// TestHTTPClientLargestBuffer verifies the largest buffer Configure takes
// serves a request, and a larger one is refused up front rather than failing
// every response.
func TestHTTPClientLargestBuffer(t *testing.T) {
	srv := newRawServer(t, reply{resp: "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"})
	c := newClient(t, srv.origin(), httpraw.MaxKVBufferLen)
	if status, body := do(t, c, "GET", "/", nil); status != 200 || body != "ok" {
		t.Fatalf("%d %q", status, body)
	}
	defer func() {
		if recover() == nil {
			t.Error("Configure took a buffer longer than httpraw.MaxKVBufferLen")
		}
	}()
	var big HTTPClient
	big.Configure(HTTPClientConfig{RawBuf: make([]byte, httpraw.MaxKVBufferLen+1), NumHeaderKVCap: 4})
}
