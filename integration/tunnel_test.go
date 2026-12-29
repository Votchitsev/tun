package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Votchitsev/tun/internal/client"
	"github.com/Votchitsev/tun/internal/server"
	"github.com/coder/websocket"
)

func TestVisitorReachesLocalService(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Service", "local")
		w.Header().Set("Location", "/elsewhere")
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
		if r.URL.Path == "/control" || r.URL.Path == "/data" {
			r.Host = "control.tun.example.test"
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
	httpClient := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(tunnel.URL, "http://"))
	}}}
	req, err := http.NewRequest(http.MethodPost, strings.Replace(public, "https://", "http://", 1)+"/hello?x=1", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := string(mustRead(resp.Body))
	if resp.StatusCode != 201 || resp.Header.Get("X-Service") != "local" || resp.Header.Get("Location") != "/elsewhere" || resp.Header.Get("Set-Cookie") != "session=abc" || body != "POST /hello?x=1 "+req.URL.Host+" payload" {
		t.Fatalf("status=%d header=%q body=%q", resp.StatusCode, resp.Header.Get("X-Service"), body)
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
		if r.URL.Path == "/control" || r.URL.Path == "/data" {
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
	wrong.CloseNow()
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
	ws.CloseNow()
	visitor := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "http://"))
	}}}
	url := strings.Replace(reg.URL, "https://", "http://", 1)
	deadline := time.Now().Add(2 * time.Second)
	for {
		res, e := visitor.Get(url)
		if e == nil {
			res.Body.Close()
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
