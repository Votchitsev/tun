package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Votchitsev/tun/internal/protocol"
	"github.com/coder/websocket"
)

// Config contains the server address, access token, and fixed loopback target.
type Config struct {
	ServerURL, Token, LocalAddress string
	OnURL                          func(string)
}

// ValidateTarget accepts only a numeric loopback address and a specified port.
func ValidateTarget(address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return errors.New("local target must include a port")
	}
	if host != "127.0.0.1" && host != "::1" {
		return errors.New("local target must use 127.0.0.1 or ::1")
	}
	if port == "" || port == "0" {
		return errors.New("local port is required")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("local port must be between 1 and 65535")
	}
	return nil
}

func wsURL(base, path string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", errors.New("server URL must use https")
	}
	u.Path = path
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// Run keeps the tunnel registered until the context is canceled.
func Run(ctx context.Context, cfg Config) error {
	if err := ValidateTarget(cfg.LocalAddress); err != nil {
		return err
	}
	if cfg.Token == "" {
		return errors.New("access token is missing")
	}
	conn, err := net.DialTimeout("tcp", cfg.LocalAddress, 3*time.Second)
	if err != nil {
		return fmt.Errorf("local service unavailable: %w", err)
	}
	_ = conn.Close()
	controlURL, err := wsURL(cfg.ServerURL, "/control")
	if err != nil {
		return err
	}
	dataURL, err := wsURL(cfg.ServerURL, "/data")
	if err != nil {
		return err
	}
	first := true
	backoff := time.Second
	var conflictSince time.Time
	for ctx.Err() == nil {
		err = runSession(ctx, cfg, controlURL, dataURL)
		if ctx.Err() != nil {
			return nil
		}
		var status *httpStatusError
		if errors.As(err, &status) {
			if status.code == 401 || status.code == 400 {
				return err
			}
			if status.code == 409 {
				if first {
					return err
				}
				if conflictSince.IsZero() {
					conflictSince = time.Now()
				}
				if time.Since(conflictSince) > 75*time.Second {
					return err
				}
			}
		}
		if errors.Is(err, errProtocol) {
			return err
		}
		first = false
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
	return nil
}

type httpStatusError struct{ code int }

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("server refused registration: HTTP %d", e.code)
}

var errProtocol = errors.New("server protocol or version error")

func runSession(ctx context.Context, cfg Config, controlURL, dataURL string) error {
	header := http.Header{"Authorization": []string{"Bearer " + cfg.Token}}
	ws, resp, err := websocket.Dial(ctx, controlURL, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		if resp != nil {
			return &httpStatusError{resp.StatusCode}
		}
		return err
	}
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(4096)
	if err = send(ws, protocol.Message{Type: "register", Version: 1}); err != nil {
		return err
	}
	_, b, err := ws.Read(ctx)
	if err != nil {
		return err
	}
	var reg protocol.Message
	if json.Unmarshal(b, &reg) != nil {
		return errProtocol
	}
	if reg.Type == "error" {
		if reg.Code == "server_busy" {
			return &httpStatusError{503}
		}
		return errProtocol
	}
	if reg.Type != "registered" || reg.URL == "" || reg.SessionSecret == "" {
		return errProtocol
	}
	if cfg.OnURL != nil {
		cfg.OnURL(reg.URL)
	}
	var mu sync.Mutex
	active := map[string]context.CancelFunc{}
	defer func() {
		mu.Lock()
		for _, cancel := range active {
			cancel()
		}
		mu.Unlock()
	}()
	for {
		_, b, err = ws.Read(ctx)
		if err != nil {
			return err
		}
		var m protocol.Message
		if json.Unmarshal(b, &m) != nil {
			return errProtocol
		}
		switch m.Type {
		case "request":
			if m.RequestID == "" {
				return errProtocol
			}
			requestCtx, cancel := context.WithCancel(ctx)
			mu.Lock()
			active[m.RequestID] = cancel
			mu.Unlock()
			go func(id string) {
				defer func() { mu.Lock(); delete(active, id); mu.Unlock(); cancel() }()
				serveRequest(requestCtx, ws, dataURL, reg.SessionSecret, id, cfg.LocalAddress)
			}(m.RequestID)
		case "cancel":
			mu.Lock()
			if cancel := active[m.RequestID]; cancel != nil {
				cancel()
			}
			mu.Unlock()
		case "error":
			return errProtocol
		default:
			return errProtocol
		}
	}
}

var sendMu sync.Mutex

func send(ws *websocket.Conn, m protocol.Message) error {
	sendMu.Lock()
	defer sendMu.Unlock()
	b, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return ws.Write(ctx, websocket.MessageText, b)
}

func serveRequest(ctx context.Context, control *websocket.Conn, dataURL, secret, id, target string) {
	local, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", target)
	if err != nil {
		_ = send(control, protocol.Message{Type: "reject", RequestID: id, Reason: "local_unavailable"})
		return
	}
	defer func() { _ = local.Close() }()
	header := http.Header{"Authorization": []string{"Bearer " + secret}, "Tun-Request-Id": []string{id}}
	ws, _, err := websocket.Dial(ctx, dataURL, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	remote := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer func() { _ = remote.Close() }()
	go func() { <-ctx.Done(); _ = remote.Close(); _ = local.Close() }()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(local, remote); _ = local.Close() }()
	go func() { defer wg.Done(); _, _ = io.Copy(remote, local); _ = remote.Close() }()
	wg.Wait()
}

// NormalizeServerURL accepts an HTTPS URL without a path.
func NormalizeServerURL(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("server URL must be an HTTPS origin")
	}
	return u.String(), nil
}
