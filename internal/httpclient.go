// Package internal holds memci's own plumbing: an HTTP/1.1 client built on
// lneto's httpraw header codec and rawsock sockets.
package internal

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/soypat/lneto/http/httpraw"
	"github.com/soypat/lneto/x/rawsock"
)

var (
	// ErrRequestTooLarge reports a request header that does not fit the part
	// of the buffer set aside for it, or its wire form the rest.
	ErrRequestTooLarge = errors.New("http: request header exceeds buffer")
	// ErrHeaderTooLarge reports a response header larger than the buffer.
	ErrHeaderTooLarge = errors.New("http: response header exceeds buffer")
	// ErrBodyTooLarge reports a response body over the limit given to
	// [HTTPClient.AppendBody].
	ErrBodyTooLarge = errors.New("http: response body exceeds limit")

	errNoRequest = errors.New("http: Do without NewRequest")
	errNoOrigin  = errors.New("http: no origin set")
	errBadStatus = errors.New("http: malformed status code")
	errBadChunk  = errors.New("http: malformed chunk")
	errChunkLine = errors.New("http: chunk size line exceeds buffer")
	errBadLength = errors.New("http: malformed Content-Length")
	errBadScheme = errors.New("http: origin scheme must be http or https")
	errNoAddr    = errors.New("http: origin host has no address")
)

// HTTPClientConfig is the memory an [HTTPClient] is fixed to by
// [HTTPClient.Configure], and how it reaches its origin.
//
// Fields open with Required or Optional and the constraint in brackets, as
// lneto's configurations do.
type HTTPClientConfig struct {
	// Required [>=256 and <=65535] buffer holding a request as it is staged
	// and written, then the response header and a window of its body. The
	// bound is httpraw's: a header buffer holds at most
	// [httpraw.MaxKVBufferLen] bytes.
	RawBuf []byte
	// Optional [0: half of RawBuf; else >=64 and <=len(RawBuf)-64] bytes of
	// RawBuf staging the request header. Its wire form is written to the rest.
	RequestBufferLim int
	// Required [>0] header fields a request may stage and a response carry.
	NumHeaderKVCap int
	// Optional [nil: system roots] TLS configuration for https origins.
	// ServerName defaults to the origin's host.
	TLS *tls.Config
	// Optional [nil: net.DefaultResolver] looks up the origin's host.
	Resolver *net.Resolver
	// Optional [0: none] bounds each TCP handshake. A context deadline
	// bounds it too.
	DialTimeout time.Duration
}

// framing is how the end of a response body is found, RFC 9112 6.3.
type framing uint8

const (
	framingDone    framing = iota // No body left: none to begin with, or read to its end.
	framingLength                 // Content-Length bytes.
	framingChunked                // Chunked transfer coding.
	framingClose                  // Until the server closes the connection.
)

// HTTPClient makes HTTP/1.1 requests to one origin over a connection it keeps
// open between them. TCP runs on a [rawsock.Conn] and TLS on crypto/tls; the
// request and response headers are written and parsed by an
// [httpraw.HeaderV1] in a buffer fixed by [HTTPClient.Configure].
//
// Making a request and reading its response allocates nothing once the
// connection is up. Dialing does: the host lookup and the TLS handshake
// allocate as the net and crypto/tls packages do.
//
// A request is staged with [HTTPClient.NewRequest] and [HTTPClient.SetHeader],
// sent with [HTTPClient.Do], and its response body read with
// [HTTPClient.Read] or [HTTPClient.AppendBody]. An HTTPClient must not be
// copied once used, nor used concurrently.
type HTTPClient struct {
	conn      rawsock.Conn
	tconn     *tls.Conn
	rw        io.ReadWriter // &conn or tconn: what requests go over.
	connected bool
	served    int // Responses read over the current connection.

	hdr      httpraw.HeaderV1
	buf      []byte
	stageLim int
	kvcap    int
	staged   bool
	head     bool // The staged request is HEAD, whose response has no body.

	tlsBase     *tls.Config
	tlsCfg      *tls.Config
	resolver    *net.Resolver
	dialTimeout time.Duration
	host        string     // DNS name or IP literal, without port or brackets.
	hostHeader  string     // Host field value: host, with the port if not the default.
	ip          netip.Addr // Valid when host is an IP literal.
	port        uint16
	useTLS      bool

	// Response state.
	status  int
	framing framing
	remain  int64 // Bytes left of the body, or of the current chunk.
	crlf    bool  // A chunk's data has been read but not the CRLF after it.
	keep    bool  // The connection may carry another request.
	bodyOff int   // Start of the body window in buf, just past the header.
	r, w    int   // Buffered body bytes are buf[r:w].
	err     error // Sticky: the response is unusable once reading it failed.

	// testRW wraps the connection's reader and writer, so tests can split
	// reads at every byte.
	testRW func(io.ReadWriter) io.ReadWriter
}

// Configure fixes the client's memory and dialing behaviour. It panics on a
// configuration that breaks the constraints documented on
// [HTTPClientConfig], as those are programming errors.
func (c *HTTPClient) Configure(cfg HTTPClientConfig) {
	lim := cfg.RequestBufferLim
	if lim == 0 {
		lim = len(cfg.RawBuf) / 2
	}
	switch {
	case len(cfg.RawBuf) < 256:
		panic("httpclient: RawBuf shorter than 256 bytes")
	case len(cfg.RawBuf) > httpraw.MaxKVBufferLen:
		panic("httpclient: RawBuf longer than httpraw.MaxKVBufferLen")
	case lim < 64 || lim > len(cfg.RawBuf)-64:
		panic("httpclient: RequestBufferLim leaves too little room on either side")
	case cfg.NumHeaderKVCap <= 0:
		panic("httpclient: NumHeaderKVCap must be positive")
	}
	c.Close()
	// Capacity past the length would let appends run on unseen.
	c.buf = cfg.RawBuf[:len(cfg.RawBuf):len(cfg.RawBuf)]
	c.stageLim, c.kvcap = lim, cfg.NumHeaderKVCap
	c.tlsBase, c.resolver, c.dialTimeout = cfg.TLS, cfg.Resolver, cfg.DialTimeout
	if c.resolver == nil {
		c.resolver = net.DefaultResolver
	}
	c.hdr.ConfigBufferGrowth(false)
	c.hdr.Reset(c.buf[:0], c.kvcap)
	c.staged, c.framing = false, framingDone
}

// SetOrigin points the client at the origin of later requests, such as
// "https://api.membrowse.com", closing any connection to the previous one.
// The scheme must be http or https; a path other than "/" is not allowed.
func (c *HTTPClient) SetOrigin(origin string) error {
	u, err := url.Parse(origin)
	if err != nil {
		return err
	}
	var port uint16
	switch u.Scheme {
	case "http":
		port = 80
	case "https":
		port = 443
	default:
		return errBadScheme
	}
	if u.Hostname() == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return errors.New("http: origin must be scheme://host[:port]")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return errors.New("http: bad origin port")
		}
		port = uint16(n)
	}
	c.Close()
	c.host, c.hostHeader, c.port, c.useTLS = u.Hostname(), u.Host, port, u.Scheme == "https"
	c.ip, _ = netip.ParseAddr(c.host)
	c.tlsCfg = nil
	if c.useTLS {
		cfg := &tls.Config{}
		if c.tlsBase != nil {
			cfg = c.tlsBase.Clone()
		}
		if cfg.ServerName == "" {
			cfg.ServerName = c.host
		}
		c.tlsCfg = cfg
	}
	return nil
}

// Close closes the connection to the origin, if open. The next request dials
// a new one.
func (c *HTTPClient) Close() error {
	if !c.connected {
		return nil
	}
	c.connected = false
	var err error
	if c.tconn != nil {
		err = c.tconn.Close() // Closes conn too.
		c.tconn = nil
	} else {
		err = c.conn.Close()
	}
	c.rw = nil
	return err
}

// NewRequest stages a request for target, the path and query of a URL on the
// origin, such as "/summary?commit=abc". The Host field is set; add others
// with [HTTPClient.SetHeader]. An unread body of the previous response is
// discarded along with its connection.
func (c *HTTPClient) NewRequest(method, target string) {
	if c.framing != framingDone || c.err != nil {
		c.Close() // The rest of a response is in the way of the next one.
	}
	c.framing, c.err, c.status = framingDone, nil, 0
	c.hdr.Reset(c.buf[:0:c.stageLim], c.kvcap)
	c.hdr.SetMethod(method)
	c.hdr.SetRequestTarget(target)
	c.hdr.SetProtocol("HTTP/1.1")
	c.hdr.Set("Host", c.hostHeader)
	c.head = method == "HEAD"
	c.staged = true
}

// SetHeader sets a field of the staged request. It reports false when the
// buffer has no room for it, in which case [HTTPClient.Do] fails with
// [ErrRequestTooLarge].
func (c *HTTPClient) SetHeader(key, value string) bool {
	return c.hdr.Set(key, value)
}

// Do sends the staged request with body, which may be nil, and reads the
// response header, returning its status code. A non-nil body is sent with its
// Content-Length. Read the response body before staging another request.
//
// The connection is dialed if not open. A request over a kept-alive
// connection the server has meanwhile closed, which fails before any of the
// response arrives, is sent once more over a new connection: the server cannot
// have answered it. A deadline on ctx bounds each read and write; cancelling
// ctx without one only interrupts dialing.
func (c *HTTPClient) Do(ctx context.Context, body []byte) (status int, err error) {
	if !c.staged {
		return 0, errNoRequest
	} else if c.port == 0 {
		return 0, errNoOrigin
	}
	c.staged = false
	if body != nil {
		c.hdr.SetInt("Content-Length", int64(len(body)), 10)
	}
	wire, err := c.hdr.AppendRequest(c.buf[c.stageLim:c.stageLim])
	if err != nil || cap(wire) != len(c.buf)-c.stageLim {
		return 0, ErrRequestTooLarge // A reallocated wire overran the buffer.
	}
	for attempt := 0; ; attempt++ {
		reused := c.connected && c.served > 0
		if !c.connected {
			if err = c.dial(ctx); err != nil {
				return 0, err
			}
		}
		deadline, _ := ctx.Deadline()
		if err = c.conn.SetDeadline(deadline); err != nil {
			c.Close()
			return 0, err
		}
		var received int
		if err = c.send(wire, body); err == nil {
			received, err = c.readHeader()
		}
		if err == nil {
			c.served++
			return c.status, nil
		}
		c.Close()
		// Reading the response header wrote nothing over the wire bytes when
		// nothing arrived, so they can be sent again as they are.
		if !reused || attempt > 0 || received > 0 || ctx.Err() != nil {
			return 0, err
		}
	}
}

func (c *HTTPClient) dial(ctx context.Context) error {
	addrs := [1]netip.Addr{c.ip}
	resolved := addrs[:]
	if !c.ip.IsValid() {
		var err error
		resolved, err = c.resolver.LookupNetIP(ctx, "ip", c.host)
		if err != nil {
			return err
		}
	}
	timeout := c.dialTimeout
	if deadline, ok := ctx.Deadline(); ok {
		left := time.Until(deadline)
		if left <= 0 {
			return context.DeadlineExceeded
		}
		if timeout == 0 || left < timeout {
			timeout = left
		}
	}
	err := errNoAddr
	for _, ip := range resolved {
		if err = c.conn.Dial(netip.AddrPortFrom(ip, c.port), timeout); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	c.connected, c.served, c.rw = true, 0, &c.conn
	if c.useTLS {
		c.tconn = tls.Client(&c.conn, c.tlsCfg)
		c.rw = c.tconn
		if err := c.tconn.HandshakeContext(ctx); err != nil {
			c.Close()
			return err
		}
	}
	if c.testRW != nil {
		c.rw = c.testRW(c.rw)
	}
	return nil
}

// send writes the request header and body. A body that fits after the header
// in the buffer goes in the same write, which spares a small request a second
// segment and the wait Nagle's algorithm puts on it.
func (c *HTTPClient) send(wire, body []byte) error {
	if len(body) <= cap(wire)-len(wire) {
		wire = append(wire, body...)
		body = nil
	}
	if _, err := c.rw.Write(wire); err != nil {
		return err
	}
	if len(body) > 0 {
		_, err := c.rw.Write(body)
		return err
	}
	return nil
}

// readHeader reads and parses the response header, skipping interim 1xx
// responses, and works out how its body is framed. It returns how many bytes
// of response arrived, which tells a connection the server closed before
// answering from one that broke partway.
func (c *HTTPClient) readHeader() (received int, err error) {
	c.hdr.Reset(c.buf[:0], c.kvcap)
	for {
		needMore := true
		if c.hdr.BufferUsed() > 0 {
			// What followed an interim response may hold the next header.
			var perr error
			if needMore, perr = c.hdr.TryParse(true); perr != nil && !needMore {
				return received, perr
			}
		}
		for needMore {
			if c.hdr.BufferFree() == 0 {
				return received, ErrHeaderTooLarge
			}
			n, err := c.hdr.ReadFromLimited(c.rw, c.hdr.BufferFree())
			received += n
			if n > 0 {
				var perr error
				if needMore, perr = c.hdr.TryParse(true); perr != nil && !needMore {
					return received, perr
				} else if !needMore {
					break
				}
			}
			if err == io.EOF && received > 0 {
				return received, io.ErrUnexpectedEOF
			} else if err != nil {
				return received, err
			}
		}
		code, _ := c.hdr.Status()
		status, ok := parseStatus(code)
		if !ok {
			return received, errBadStatus
		}
		parsed, used := c.hdr.BufferParsed(), c.hdr.BufferUsed()
		if status >= 200 || status == 101 {
			c.status, c.bodyOff, c.r, c.w = status, parsed, parsed, used
			return received, c.frame()
		}
		// An interim response: what followed it starts the next header.
		surplus := c.buf[parsed:used]
		c.hdr.Reset(c.buf[:0], c.kvcap)
		if len(surplus) > 0 {
			if err := c.hdr.ReadFromBytes(surplus); err != nil {
				return received, err
			}
		}
	}
}

func parseStatus(code []byte) (int, bool) {
	if len(code) != 3 {
		return 0, false
	}
	n := 0
	for _, b := range code {
		if b < '0' || b > '9' {
			return 0, false
		}
		n = n*10 + int(b-'0')
	}
	return n, n >= 100
}

// frame decides how the response body ends, RFC 9112 6.3.
func (c *HTTPClient) frame() error {
	c.keep = !c.hdr.ConnectionClose()
	c.remain, c.crlf = 0, false
	te := c.hdr.GetFold("Transfer-Encoding")
	length, hasLength, lengthErr := c.hdr.ContentLength()
	switch {
	case c.head || c.status < 200 || c.status == 204 || c.status == 304:
		c.framing = framingDone
	case te != nil:
		c.framing = framingClose
		if lastCodingChunked(te) {
			c.framing = framingChunked
		}
		if hasLength {
			c.keep = false // Both framings at once is a smuggling hazard: do not reuse.
		}
	case lengthErr != nil || hasLength && length < 0:
		c.keep = false
		return errBadLength
	case hasLength:
		c.framing, c.remain = framingLength, length
	default:
		c.framing = framingClose
	}
	if c.framing == framingClose {
		c.keep = false
	}
	if c.framing == framingLength && c.remain == 0 || c.framing == framingDone {
		c.finish()
	}
	return nil
}

// lastCodingChunked reports whether the last transfer coding listed is
// chunked, which is what makes a body chunk-framed.
func lastCodingChunked(te []byte) bool {
	end := len(te)
	for end > 0 && (te[end-1] == ' ' || te[end-1] == '\t') {
		end--
	}
	start := end
	for start > 0 && te[start-1] != ',' {
		start--
	}
	for start < end && (te[start] == ' ' || te[start] == '\t') {
		start++
	}
	const chunked = "chunked"
	if end-start != len(chunked) {
		return false
	}
	for i := range len(chunked) {
		if te[start+i]|0x20 != chunked[i] { // Letters only, so folding is setting 0x20.
			return false
		}
	}
	return true
}

// Status returns the status code of the last response, or 0 if there is none.
func (c *HTTPClient) Status() int { return c.status }

// ResponseHeader returns the first value of the response field named key,
// compared without regard to case. It aliases the buffer, and is valid until
// the next [HTTPClient.NewRequest].
func (c *HTTPClient) ResponseHeader(key string) []byte {
	if c.status == 0 {
		return nil
	}
	return c.hdr.GetFold(key)
}

// Read reads the response body, returning [io.EOF] at its end.
func (c *HTTPClient) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	} else if len(p) == 0 {
		return 0, nil
	}
	switch c.framing {
	case framingDone:
		return 0, io.EOF
	case framingChunked:
		if c.remain == 0 {
			if err := c.nextChunk(); err != nil {
				return 0, c.fail(err)
			} else if c.framing == framingDone {
				return 0, io.EOF
			}
		}
	}
	if c.framing != framingClose && int64(len(p)) > c.remain {
		p = p[:c.remain]
	}
	var n int
	if c.r < c.w {
		n = copy(p, c.buf[c.r:c.w])
		c.r += n
	} else {
		var err error
		n, err = c.rw.Read(p)
		if err == io.EOF && c.framing == framingClose {
			c.finish()
			return n, io.EOF
		} else if err == io.EOF {
			return n, c.fail(io.ErrUnexpectedEOF)
		} else if err != nil {
			return n, c.fail(err)
		}
	}
	if c.framing != framingClose {
		c.remain -= int64(n)
		if c.remain == 0 {
			if c.framing == framingLength {
				c.finish()
			} else {
				c.crlf = true
			}
		}
	}
	return n, nil
}

// AppendBody appends the rest of the response body to dst, failing with
// [ErrBodyTooLarge] once more than limit bytes would be appended. dst grows
// only if it lacks the capacity.
func (c *HTTPClient) AppendBody(dst []byte, limit int) ([]byte, error) {
	start := len(dst)
	for {
		if len(dst) == cap(dst) {
			dst = slices.Grow(dst, 512)
		}
		room := dst[len(dst):cap(dst)]
		if over := start + limit + 1 - len(dst); len(room) > over {
			room = room[:over] // One past the limit tells a body at it from one over it.
		}
		n, err := c.Read(room)
		dst = dst[:len(dst)+n]
		if len(dst)-start > limit {
			return dst[:start+limit], c.fail(ErrBodyTooLarge)
		} else if err == io.EOF {
			return dst, nil
		} else if err != nil {
			return dst, err
		}
	}
}

// nextChunk reads up to the data of the next chunk, setting remain to its
// size, or past the last chunk and its trailer section, finishing the body.
func (c *HTTPClient) nextChunk() error {
	if c.crlf {
		line, err := c.readLine()
		if err != nil {
			return err
		} else if len(line) != 0 {
			return errBadChunk
		}
		c.crlf = false
	}
	line, err := c.readLine()
	if err != nil {
		return err
	}
	size, err := parseChunkSize(line)
	if err != nil {
		return err
	}
	if size > 0 {
		c.remain = size
		return nil
	}
	for { // Trailer fields, which are not kept, up to an empty line.
		line, err := c.readLine()
		if err != nil {
			return err
		} else if len(line) == 0 {
			c.finish()
			return nil
		}
	}
}

// parseChunkSize parses a chunk size line: hexadecimal digits, then optional
// extensions after a ';', which are ignored.
func parseChunkSize(line []byte) (int64, error) {
	var size int64
	i := 0
	for ; i < len(line); i++ {
		b := line[i] | 0x20
		var d byte
		switch {
		case '0' <= line[i] && line[i] <= '9':
			d = line[i] - '0'
		case 'a' <= b && b <= 'f':
			d = b - 'a' + 10
		default:
			goto digitsDone
		}
		if size > (1<<62)>>4 {
			return 0, errBadChunk
		}
		size = size<<4 | int64(d)
	}
digitsDone:
	if i == 0 {
		return 0, errBadChunk
	}
	for ; i < len(line); i++ {
		if line[i] == ';' {
			break
		} else if line[i] != ' ' && line[i] != '\t' {
			return 0, errBadChunk
		}
	}
	return size, nil
}

// readLine returns the next line of the body window without its line ending,
// reading more of the response as needed. It aliases the buffer until the
// next read.
func (c *HTTPClient) readLine() ([]byte, error) {
	for scanned := c.r; ; {
		for i := scanned; i < c.w; i++ {
			if c.buf[i] == '\n' {
				line := c.buf[c.r:i]
				c.r = i + 1
				if len(line) > 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
				return line, nil
			}
		}
		// No line ending buffered: move what is to the front of the window
		// and read more after it.
		n := copy(c.buf[c.bodyOff:], c.buf[c.r:c.w])
		c.r, c.w = c.bodyOff, c.bodyOff+n
		scanned = c.w
		if c.w == len(c.buf) {
			return nil, errChunkLine
		}
		m, err := c.rw.Read(c.buf[c.w:])
		c.w += m
		if err == io.EOF {
			return nil, io.ErrUnexpectedEOF
		} else if err != nil {
			return nil, err
		}
	}
}

// finish marks the body read to its end, closing the connection unless it
// can carry the next request.
func (c *HTTPClient) finish() {
	c.framing = framingDone
	if c.r != c.w {
		c.keep = false // Bytes past the body: the stream is out of step.
	}
	if !c.keep {
		c.Close()
	}
}

// fail makes err the outcome of every later read of the response, and drops
// the connection, whose stream is now out of step with the response.
func (c *HTTPClient) fail(err error) error {
	if c.err == nil {
		c.err = err
		c.Close()
	}
	return c.err
}
