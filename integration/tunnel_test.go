package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Votchitsev/tun/internal/client"
	"github.com/Votchitsev/tun/internal/server"
	"github.com/coder/websocket"
)

func TestVisitorReachesLocalService(t *testing.T) {
	parallel := make(chan struct{})
	var arrivals atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/parallel" {
			if arrivals.Add(1) == 2 {
				close(parallel)
			}
			select {
			case <-parallel:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("X-Service", "local")
		w.Header().Set("Location", "/elsewhere")
		w.Header().Set("X-Observed-For", r.Header.Get("X-Forwarded-For"))
		w.Header().Set("X-Observed-Proto", r.Header.Get("X-Forwarded-Proto"))
		w.Header().Set("X-Observed-Forwarded", r.Header.Get("Forwarded"))
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc"})
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, r.Method+" "+r.URL.RequestURI()+" "+r.Host+" "+string(mustRead(r.Body)))
	}))
	defer local.Close()
	store := server.NewMemoryTokens()
	token, _, err := store.Create("test")
	if err != nil {
		t.Fatal(err)
	}
	handler := server.New(server.Config{Tokens: store, Zone: "tun.example.test"})
	tunnel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "127.0.0.1:") {
			r.Host = "control.tun.example.test"
		} else {
			r.Header.Set("X-Forwarded-For", "203.0.113.7")
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		handler.ServeHTTP(w, r)
	}))
	defer tunnel.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	urls := make(chan string, 1)
	go func() {
		_ = client.Run(ctx, client.Config{ServerURL: tunnel.URL, Token: token, LocalAddress: strings.TrimPrefix(local.URL, "http://"), OnURL: func(u string) { urls <- u }})
	}()
	var public string
	select {
	case public = <-urls:
	case <-time.After(3 * time.Second):
		t.Fatal("registration timed out")
	}
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(tunnel.URL, "http://"))
	}}}
	req, err := http.NewRequest(http.MethodPost, strings.Replace(public, "https://", "http://", 1)+"/hello?x=1", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Forwarded", "for=evil")
	req.Header.Set("X-Forwarded-For", "evil")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := string(mustRead(resp.Body))
	if resp.StatusCode != 201 || resp.Header.Get("X-Service") != "local" || resp.Header.Get("Location") != "/elsewhere" || resp.Header.Get("Set-Cookie") != "session=abc" || resp.Header.Get("X-Observed-For") != "203.0.113.7" || resp.Header.Get("X-Observed-Proto") != "https" || resp.Header.Get("X-Observed-Forwarded") != "" || body != "POST /hello?x=1 "+req.URL.Host+" payload" {
		t.Fatalf("status=%d header=%q body=%q", resp.StatusCode, resp.Header.Get("X-Service"), body)
	}
	get, err := httpClient.Get(strings.Replace(public, "https://", "http://", 1) + "/control")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = get.Body.Close() }()
	if get.StatusCode != 201 || !strings.HasPrefix(string(mustRead(get.Body)), "GET /control ") {
		t.Fatalf("public /control status=%d", get.StatusCode)
	}
	upgrade, _ := http.NewRequest(http.MethodGet, strings.Replace(public, "https://", "http://", 1)+"/upgrade", nil)
	upgrade.Header.Set("Connection", "Upgrade")
	upgrade.Header.Set("Upgrade", "websocket")
	unsupported, err := httpClient.Do(upgrade)
	if err != nil {
		t.Fatal(err)
	}
	_ = unsupported.Body.Close()
	if unsupported.StatusCode != 501 {
		t.Fatalf("Upgrade status=%d", unsupported.StatusCode)
	}
	parallelResults := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.Replace(public, "https://", "http://", 1)+"/parallel", nil)
			res, e := httpClient.Do(req)
			if e != nil {
				parallelResults <- 0
				return
			}
			_ = res.Body.Close()
			parallelResults <- res.StatusCode
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case status := <-parallelResults:
			if status != 201 {
				t.Fatalf("parallel status=%d", status)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("parallel requests blocked")
		}
	}
	local.Close()
	failed, err := httpClient.Get(strings.Replace(public, "https://", "http://", 1) + "/after-stop")
	if err != nil {
		t.Fatal(err)
	}
	_ = failed.Body.Close()
	if failed.StatusCode != 502 {
		t.Fatalf("stopped local service status=%d", failed.StatusCode)
	}
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for {
		gone, e := httpClient.Get(strings.Replace(public, "https://", "http://", 1) + "/old")
		if e == nil {
			_ = gone.Body.Close()
			if gone.StatusCode == 404 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("old URL remained active: %v", e)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mustRead(r io.Reader) []byte { b, _ := io.ReadAll(r); return b }

func TestControlAuthorizationAndSessionLifecycle(t *testing.T) {
	store := server.NewMemoryTokens()
	token, _, err := store.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	h := server.New(server.Config{Tokens: store, Zone: "tun.example.test"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "127.0.0.1:") {
			r.Host = "control.tun.example.test"
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/control"
	_, resp, err := websocket.Dial(context.Background(), u, nil)
	if err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("missing token: response=%v err=%v", resp, err)
	}
	head := http.Header{"Authorization": []string{"Bearer " + token}}
	wrong, _, err := websocket.Dial(context.Background(), u, &websocket.DialOptions{HTTPHeader: head})
	if err != nil {
		t.Fatal(err)
	}
	_ = wrong.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register","version":2}`))
	_, b, err := wrong.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(b, &m)
	if m.Code != "unsupported_version" {
		t.Fatalf("version error = %q", m.Code)
	}
	_ = wrong.CloseNow()
	binary, _, err := websocket.Dial(context.Background(), u, &websocket.DialOptions{HTTPHeader: head})
	if err != nil {
		t.Fatal(err)
	}
	_ = binary.Write(context.Background(), websocket.MessageBinary, []byte(`{"type":"register","version":1}`))
	_, b, err = binary.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(b, &m)
	if m.Code != "protocol_error" {
		t.Fatalf("binary registration error=%q", m.Code)
	}
	_ = binary.CloseNow()
	ws, _, err := websocket.Dial(context.Background(), u, &websocket.DialOptions{HTTPHeader: head})
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register","version":1}`))
	_, b, err = ws.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		URL string `json:"url"`
	}
	_ = json.Unmarshal(b, &reg)
	if reg.URL == "" {
		t.Fatal("no URL")
	}
	_, resp, err = websocket.Dial(context.Background(), u, &websocket.DialOptions{HTTPHeader: head})
	if err == nil || resp == nil || resp.StatusCode != 409 {
		t.Fatalf("occupied token: response=%v err=%v", resp, err)
	}
	_ = ws.CloseNow()
	visitor := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "http://"))
	}}}
	url := strings.Replace(reg.URL, "https://", "http://", 1)
	deadline := time.Now().Add(2 * time.Second)
	for {
		res, e := visitor.Get(url)
		if e == nil {
			_ = res.Body.Close()
			if res.StatusCode == 404 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("old URL remained active: %v", e)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReconnectIssuesNewURL(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer local.Close()
	store := server.NewMemoryTokens()
	token, _, err := store.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	h := server.New(server.Config{Tokens: store, Zone: "tun.example.test"})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "127.0.0.1:") {
			r.Host = "control.tun.example.test"
		}
		h.ServeHTTP(w, r)
	}))
	hijacked := make(chan net.Conn, 2)
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			hijacked <- c
		}
	}
	srv.Start()
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	urls := make(chan string, 3)
	go func() {
		_ = client.Run(ctx, client.Config{ServerURL: srv.URL, Token: token, LocalAddress: strings.TrimPrefix(local.URL, "http://"), OnURL: func(u string) { urls <- u }})
	}()
	var first, second string
	select {
	case first = <-urls:
	case <-time.After(3 * time.Second):
		t.Fatal("first registration timed out")
	}
	select {
	case c := <-hijacked:
		_ = c.Close()
	case <-time.After(time.Second):
		t.Fatal("control connection unavailable")
	}
	select {
	case second = <-urls:
	case <-time.After(5 * time.Second):
		t.Fatal("reconnection timed out")
	}
	if first == second {
		t.Fatal("reused public URL")
	}
	visitor := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "http://"))
	}}}
	for _, tc := range []struct {
		url  string
		want int
	}{{first, 404}, {second, 204}} {
		res, e := visitor.Get(strings.Replace(tc.url, "https://", "http://", 1))
		if e != nil {
			t.Fatal(e)
		}
		_ = res.Body.Close()
		if res.StatusCode != tc.want {
			t.Fatalf("URL %q: status=%d want=%d", tc.url, res.StatusCode, tc.want)
		}
	}
}

func TestPendingRequestLimitAndDataBinding(t *testing.T) {
	store := server.NewMemoryTokens()
	token, _, err := store.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	h := server.New(server.Config{Tokens: store, Zone: "tun.example.test", MaxRequests: 1, DataTimeout: 200 * time.Millisecond, RequestTimeout: 500 * time.Millisecond, IdleTimeout: 50 * time.Millisecond, MaxBody: 4, MaxHeaders: 100})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "127.0.0.1:") {
			r.Host = "control.tun.example.test"
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	ws, _, err := websocket.Dial(context.Background(), base+"/control", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	_ = ws.Write(context.Background(), websocket.MessageText, []byte(`{"type":"register","version":1}`))
	_, b, err := ws.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		URL    string `json:"url"`
		Secret string `json:"session_secret"`
	}
	if json.Unmarshal(b, &reg) != nil || reg.URL == "" {
		t.Fatal("registration failed")
	}
	visitor := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "http://"))
	}}}
	public := strings.Replace(reg.URL, "https://", "http://", 1)
	first := make(chan int, 1)
	go func() {
		res, e := visitor.Get(public + "/slow")
		if e != nil {
			first <- 0
			return
		}
		_ = res.Body.Close()
		first <- res.StatusCode
	}()
	_, b, err = ws.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(b, &m)
	if m.RequestID == "" {
		t.Fatal("request notification missing")
	}
	badHeader := http.Header{"Authorization": []string{"Bearer " + reg.Secret}, "Tun-Request-Id": []string{"wrong"}}
	_, res, err := websocket.Dial(context.Background(), base+"/data", &websocket.DialOptions{HTTPHeader: badHeader})
	if err == nil || res == nil || res.StatusCode != 404 {
		t.Fatalf("foreign request: response=%v err=%v", res, err)
	}
	busy, err := visitor.Get(public + "/busy")
	if err != nil {
		t.Fatal(err)
	}
	_ = busy.Body.Close()
	if busy.StatusCode != 503 {
		t.Fatalf("capacity status=%d", busy.StatusCode)
	}
	select {
	case code := <-first:
		if code != 504 {
			t.Fatalf("data timeout status=%d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("data timeout hung")
	}
	tooLarge, err := visitor.Post(public+"/oversized", "text/plain", strings.NewReader("12345"))
	if err != nil {
		t.Fatal(err)
	}
	_ = tooLarge.Body.Close()
	if tooLarge.StatusCode != 413 {
		t.Fatalf("oversized body status=%d", tooLarge.StatusCode)
	}
	largeHeaders, _ := http.NewRequest(http.MethodGet, public+"/headers", nil)
	largeHeaders.Header.Set("X-Large", strings.Repeat("a", 200))
	tooMany, err := visitor.Do(largeHeaders)
	if err != nil {
		t.Fatal(err)
	}
	_ = tooMany.Body.Close()
	if tooMany.StatusCode != 431 {
		t.Fatalf("oversized headers status=%d", tooMany.StatusCode)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelReq, _ := http.NewRequestWithContext(cancelCtx, http.MethodGet, public+"/cancel", nil)
	visitorDone := make(chan struct{})
	go func() {
		res, e := visitor.Do(cancelReq)
		if e == nil {
			_ = res.Body.Close()
		}
		close(visitorDone)
	}()
	readCtx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	_, b, err = ws.Read(readCtx)
	if err != nil {
		t.Fatal(err)
	}
	var cancellation struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(b, &cancellation)
	if cancellation.Type != "request" {
		t.Fatalf("unexpected control message %q", cancellation.Type)
	}
	cancel()
	_, b, err = ws.Read(readCtx)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(b, &cancellation)
	if cancellation.Type != "cancel" {
		t.Fatalf("cancellation message=%q", cancellation.Type)
	}
	select {
	case <-visitorDone:
	case <-time.After(time.Second):
		t.Fatal("visitor cancellation hung")
	}
	badHeader.Set("Tun-Request-Id", cancellation.RequestID)
	_, res, err = websocket.Dial(context.Background(), base+"/data", &websocket.DialOptions{HTTPHeader: badHeader})
	if err == nil || res == nil || res.StatusCode != 404 {
		t.Fatalf("canceled request: response=%v err=%v", res, err)
	}
	badHeader.Set("Tun-Request-Id", m.RequestID)
	_, res, err = websocket.Dial(context.Background(), base+"/data", &websocket.DialOptions{HTTPHeader: badHeader})
	if err == nil || res == nil || res.StatusCode != 404 {
		t.Fatalf("late request: response=%v err=%v", res, err)
	}
	boundDone := make(chan struct{})
	go func() {
		res, e := visitor.Get(public + "/bound")
		if e == nil {
			_ = res.Body.Close()
		}
		close(boundDone)
	}()
	_, b, err = ws.Read(readCtx)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(b, &m)
	badHeader.Set("Tun-Request-Id", m.RequestID)
	bound, _, err := websocket.Dial(context.Background(), base+"/data", &websocket.DialOptions{HTTPHeader: badHeader})
	if err != nil {
		t.Fatal(err)
	}
	_, res, err = websocket.Dial(context.Background(), base+"/data", &websocket.DialOptions{HTTPHeader: badHeader})
	if err == nil || res == nil || res.StatusCode != 404 {
		t.Fatalf("replayed request: response=%v err=%v", res, err)
	}
	_ = bound.CloseNow()
	select {
	case <-boundDone:
	case <-time.After(time.Second):
		t.Fatal("bound request hung")
	}
	idleResult := make(chan int, 1)
	go func() {
		res, e := visitor.Get(public + "/idle")
		if e != nil {
			idleResult <- 0
			return
		}
		_ = res.Body.Close()
		idleResult <- res.StatusCode
	}()
	ctxIdle, stopIdle := context.WithTimeout(context.Background(), time.Second)
	defer stopIdle()
	_, b, err = ws.Read(ctxIdle)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(b, &m)
	badHeader.Set("Tun-Request-Id", m.RequestID)
	idle, _, err := websocket.Dial(context.Background(), base+"/data", &websocket.DialOptions{HTTPHeader: badHeader})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idle.CloseNow() }()
	select {
	case code := <-idleResult:
		if code != 504 {
			t.Fatalf("idle timeout status=%d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("idle request hung")
	}
}
