package server

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Votchitsev/tun/internal/protocol"
	"github.com/coder/websocket"
)

// Config contains the server's limits and public zone.
type Config struct {
	Tokens                                         *Tokens
	Zone                                           string
	MaxSessions, MaxRequests, MaxRequestsPerTunnel int
	DataTimeout, RequestTimeout, IdleTimeout       time.Duration
	MaxBody, MaxHeaders                            int64
}

type pending struct {
	ready  chan net.Conn
	reject chan struct{}
	done   chan struct{}
	conn   net.Conn
}
type session struct {
	name, tokenID, secret string
	ws                    *websocket.Conn
	mu                    sync.Mutex
	requests              map[string]*pending
	closed                chan struct{}
	writeMu               sync.Mutex
	once                  sync.Once
}
type handler struct {
	cfg      Config
	mu       sync.Mutex
	byName   map[string]*session
	byToken  map[string]*session
	reserved map[string]bool
	bySecret map[string]*session
	used     map[string]bool
	requests int
}

// New builds the server HTTP handler.
func New(cfg Config) http.Handler {
	if cfg.Zone == "" {
		cfg.Zone = "tun.votchitsev.dev"
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 128
	}
	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = 64
	}
	if cfg.MaxRequestsPerTunnel <= 0 {
		cfg.MaxRequestsPerTunnel = 16
	}
	if cfg.DataTimeout <= 0 {
		cfg.DataTimeout = 10 * time.Second
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 2 * time.Minute
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = time.Minute
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 10 << 20
	}
	if cfg.MaxHeaders <= 0 {
		cfg.MaxHeaders = 32 << 10
	}
	return &handler{cfg: cfg, byName: map[string]*session{}, byToken: map[string]*session{}, reserved: map[string]bool{}, bySecret: map[string]*session{}, used: map[string]bool{}}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.Host, "control."+h.cfg.Zone) {
		switch r.URL.Path {
		case "/control":
			h.control(w, r)
		case "/data":
			h.data(w, r)
		default:
			http.NotFound(w, r)
		}
		return
	}
	h.visitor(w, r)
}

func bearer(r *http.Request) string {
	v := r.Header.Get("Authorization")
	if !strings.HasPrefix(v, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(v, "Bearer ")
}
func (s *session) send(m protocol.Message) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	b, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.ws.Write(ctx, websocket.MessageText, b)
}
func (s *session) error(code string) { _ = s.send(protocol.Message{Type: "error", Code: code}) }

func (h *handler) control(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Tokens == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	id := h.cfg.Tokens.find(bearer(r))
	if id == "" {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	h.mu.Lock()
	_, busy := h.byToken[id]
	busy = busy || h.reserved[id]
	if !busy {
		h.reserved[id] = true
	}
	h.mu.Unlock()
	if busy {
		http.Error(w, "Conflict", http.StatusConflict)
		return
	}
	defer func() { h.mu.Lock(); delete(h.reserved, id); h.mu.Unlock() }()
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(4096)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	typ, b, err := ws.Read(ctx)
	cancel()
	if err != nil {
		return
	}
	var m protocol.Message
	if typ != websocket.MessageText || json.Unmarshal(b, &m) != nil || m.Type != "register" {
		s := &session{ws: ws}
		s.error("protocol_error")
		return
	}
	if m.Version != 1 {
		s := &session{ws: ws}
		s.error("unsupported_version")
		return
	}
	h.mu.Lock()
	if len(h.byName) >= h.cfg.MaxSessions {
		h.mu.Unlock()
		s := &session{ws: ws}
		s.error("server_busy")
		return
	}
	if _, exists := h.byToken[id]; exists {
		h.mu.Unlock()
		s := &session{ws: ws}
		s.error("protocol_error")
		return
	}
	name, err := randomHex(16)
	if err != nil {
		h.mu.Unlock()
		return
	}
	for h.used[name] {
		name, err = randomHex(16)
		if err != nil {
			h.mu.Unlock()
			return
		}
	}
	secret, err := randomHex(32)
	if err != nil {
		h.mu.Unlock()
		return
	}
	s := &session{name: name, tokenID: id, secret: secret, ws: ws, requests: map[string]*pending{}, closed: make(chan struct{})}
	h.byName[name] = s
	h.byToken[id] = s
	h.bySecret[secret] = s
	h.used[name] = true
	activeSessions := len(h.byName)
	h.mu.Unlock()
	log.Printf("tunnel registered name=%s sessions=%d", name, activeSessions)
	defer h.closeSession(s)
	if s.send(protocol.Message{Type: "registered", URL: "https://" + name + "." + h.cfg.Zone, SessionSecret: secret}) != nil {
		return
	}
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-s.closed:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				err := ws.Ping(ctx)
				cancel()
				if err != nil {
					_ = ws.CloseNow()
					return
				}
			}
		}
	}()
	for {
		typ, b, err := ws.Read(context.Background())
		if err != nil {
			return
		}
		if typ != websocket.MessageText || json.Unmarshal(b, &m) != nil {
			s.error("protocol_error")
			return
		}
		if m.Type != "reject" || m.Reason != "local_unavailable" || m.RequestID == "" {
			s.error("protocol_error")
			return
		}
		s.mu.Lock()
		p := s.requests[m.RequestID]
		if p != nil {
			select {
			case p.reject <- struct{}{}:
			default:
			}
		}
		s.mu.Unlock()
	}
}

func (h *handler) closeSession(s *session) {
	s.once.Do(func() {
		h.mu.Lock()
		delete(h.byName, s.name)
		delete(h.byToken, s.tokenID)
		delete(h.bySecret, s.secret)
		activeSessions := len(h.byName)
		h.mu.Unlock()
		log.Printf("tunnel closed name=%s sessions=%d", s.name, activeSessions)
		close(s.closed)
		_ = s.ws.CloseNow()
		s.mu.Lock()
		for _, p := range s.requests {
			if p.conn != nil {
				_ = p.conn.Close()
			}
		}
		s.mu.Unlock()
	})
}

func (h *handler) data(w http.ResponseWriter, r *http.Request) {
	secret := bearer(r)
	id := r.Header.Get("Tun-Request-ID")
	h.mu.Lock()
	var s *session
	for key, v := range h.bySecret {
		if subtle.ConstantTimeCompare([]byte(key), []byte(secret)) == 1 {
			s = v
			break
		}
	}
	h.mu.Unlock()
	if s == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	p := s.requests[id]
	if p == nil || p.conn != nil {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	// Hold the session lock through Upgrade so a second channel cannot claim this request.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		s.mu.Unlock()
		return
	}
	conn := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	ws.SetReadLimit(h.cfg.MaxBody + h.cfg.MaxHeaders + 8192)
	p.conn = conn
	s.mu.Unlock()
	select {
	case p.ready <- conn:
	case <-p.done:
		_ = conn.Close()
	}
	<-p.done
}

func (h *handler) visitor(w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(strings.TrimSuffix(r.Host, "."))
	suffix := "." + h.cfg.Zone
	if !strings.HasSuffix(host, suffix) {
		http.NotFound(w, r)
		return
	}
	label := strings.TrimSuffix(host, suffix)
	if label == "" || strings.Contains(label, ".") || label == "control" {
		http.NotFound(w, r)
		return
	}
	h.mu.Lock()
	s := h.byName[label]
	if s == nil {
		h.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if h.requests >= h.cfg.MaxRequests {
		h.mu.Unlock()
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	s.mu.Lock()
	if len(s.requests) >= h.cfg.MaxRequestsPerTunnel {
		s.mu.Unlock()
		h.mu.Unlock()
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	id, err := randomHex(16)
	if err != nil {
		s.mu.Unlock()
		h.mu.Unlock()
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	p := &pending{ready: make(chan net.Conn, 1), reject: make(chan struct{}, 1), done: make(chan struct{})}
	s.requests[id] = p
	h.requests++
	activeRequests := h.requests
	s.mu.Unlock()
	h.mu.Unlock()
	log.Printf("request started tunnel=%s active_requests=%d", s.name, activeRequests)
	defer func() {
		s.mu.Lock()
		delete(s.requests, id)
		close(p.done)
		if p.conn != nil {
			_ = p.conn.Close()
		}
		s.mu.Unlock()
		h.mu.Lock()
		h.requests--
		activeRequests := h.requests
		h.mu.Unlock()
		log.Printf("request finished tunnel=%s active_requests=%d", s.name, activeRequests)
	}()
	if r.Method == http.MethodConnect || r.Header.Get("Upgrade") != "" {
		http.Error(w, "Not Implemented", http.StatusNotImplemented)
		return
	}
	if r.ContentLength > h.cfg.MaxBody {
		http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
		return
	}
	if headerSize(r.Header) > h.cfg.MaxHeaders {
		http.Error(w, "Request Header Fields Too Large", http.StatusRequestHeaderFieldsTooLarge)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.cfg.RequestTimeout)
	defer cancel()
	if s.send(protocol.Message{Type: "request", RequestID: id}) != nil {
		h.closeSession(s)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	var conn net.Conn
	timer := time.NewTimer(h.cfg.DataTimeout)
	defer timer.Stop()
	select {
	case conn = <-p.ready:
		select {
		case <-s.closed:
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return
		default:
		}
	case <-p.reject:
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	case <-timer.C:
		http.Error(w, "Gateway Timeout", http.StatusGatewayTimeout)
		return
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.requests, id)
		s.mu.Unlock()
		if r.Context().Err() == nil {
			http.Error(w, "Gateway Timeout", http.StatusGatewayTimeout)
		}
		_ = s.send(protocol.Message{Type: "cancel", RequestID: id})
		return
	case <-s.closed:
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	defer func() { _ = conn.Close() }()
	if d, ok := ctx.Deadline(); ok {
		conn = &activityConn{Conn: conn, idle: h.cfg.IdleTimeout, total: d}
	}
	completed := make(chan struct{})
	defer close(completed)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-completed:
		}
	}()
	out := r.Clone(ctx)
	out.RequestURI = ""
	out.Header = r.Header.Clone()
	stripHop(out.Header)
	for k := range out.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-forwarded-") || strings.EqualFold(k, "Forwarded") {
			out.Header.Del(k)
		}
	}
	if r.RemoteAddr != "" && (strings.HasPrefix(r.RemoteAddr, "127.0.0.1:") || strings.HasPrefix(r.RemoteAddr, "[::1]:")) {
		out.Header.Set("X-Forwarded-For", r.Header.Get("X-Forwarded-For"))
	}
	out.Header.Set("X-Forwarded-Proto", "https")
	var limited *limitedBody
	if out.Body != nil {
		limited = &limitedBody{r: r.Body, max: h.cfg.MaxBody}
		out.Body = limited
	}
	if err := out.Write(conn); err != nil {
		if limited != nil && limited.exceeded {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
		} else if timedOut(err, ctx) {
			http.Error(w, "Gateway Timeout", http.StatusGatewayTimeout)
		} else {
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
		}
		return
	}
	response, err := http.ReadResponse(bufio.NewReader(&headerReader{r: conn, max: h.cfg.MaxHeaders}), out)
	if err != nil {
		if timedOut(err, ctx) {
			http.Error(w, "Gateway Timeout", http.StatusGatewayTimeout)
		} else {
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
		}
		return
	}
	defer func() { _ = response.Body.Close() }()
	if headerSize(response.Header) > h.cfg.MaxHeaders || response.ContentLength > h.cfg.MaxBody {
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
		return
	}
	stripHop(response.Header)
	for k, v := range response.Header {
		for _, one := range v {
			w.Header().Add(k, one)
		}
	}
	w.WriteHeader(response.StatusCode)
	if _, err = io.Copy(w, io.LimitReader(response.Body, h.cfg.MaxBody)); err != nil {
		panic(http.ErrAbortHandler)
	}
	var extra [1]byte
	if n, _ := response.Body.Read(extra[:]); n > 0 {
		panic(http.ErrAbortHandler)
	}
}

func timedOut(err error, ctx context.Context) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type activityConn struct {
	net.Conn
	idle  time.Duration
	total time.Time
}

func (c *activityConn) deadline() time.Time {
	d := time.Now().Add(c.idle)
	if c.total.Before(d) {
		return c.total
	}
	return d
}
func (c *activityConn) Read(p []byte) (int, error) {
	d := c.deadline()
	_ = c.SetReadDeadline(d)
	n, err := c.Conn.Read(p)
	if err != nil && !time.Now().Before(d) {
		return n, context.DeadlineExceeded
	}
	return n, err
}
func (c *activityConn) Write(p []byte) (int, error) {
	d := c.deadline()
	_ = c.SetWriteDeadline(d)
	n, err := c.Conn.Write(p)
	if err != nil && !time.Now().Before(d) {
		return n, context.DeadlineExceeded
	}
	return n, err
}

type headerReader struct {
	r         io.Reader
	max, read int64
	tail      string
	done      bool
}

func (h *headerReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if h.done {
		return n, err
	}
	for _, b := range p[:n] {
		h.read++
		h.tail += string(b)
		if len(h.tail) > 4 {
			h.tail = h.tail[1:]
		}
		if h.tail == "\r\n\r\n" {
			h.done = true
			break
		}
		if h.read > h.max {
			return 0, errors.New("response headers too large")
		}
	}
	return n, err
}

type limitedBody struct {
	r         io.ReadCloser
	max, read int64
	exceeded  bool
}

func (l *limitedBody) Read(p []byte) (int, error) {
	if l.read >= l.max {
		var one [1]byte
		n, err := l.r.Read(one[:])
		if n > 0 {
			l.exceeded = true
			return 0, errors.New("request body too large")
		}
		return 0, err
	}
	if int64(len(p)) > l.max-l.read {
		p = p[:l.max-l.read]
	}
	n, err := l.r.Read(p)
	l.read += int64(n)
	return n, err
}
func (l *limitedBody) Close() error { return l.r.Close() }

func headerSize(h http.Header) int64 {
	var n int64
	for k, v := range h {
		n += int64(len(k))
		for _, x := range v {
			n += int64(len(x) + 4)
		}
	}
	return n
}
func stripHop(h http.Header) {
	for _, k := range strings.Split(h.Get("Connection"), ",") {
		h.Del(strings.TrimSpace(k))
	}
	for _, k := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(k)
	}
}
