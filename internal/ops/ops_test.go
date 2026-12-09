package ops

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestHealthEndpoints(t *testing.T) {
	h := &Health{}
	mux := AdminMux(h)
	get := func(path string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), "GET", path, nil))
		return rec.Code
	}
	if get("/healthz") != 200 {
		t.Fatal("healthz must always be 200 while the process serves")
	}
	if get("/readyz") != 503 {
		t.Fatal("readyz must be 503 before SetReady(true)")
	}
	h.SetReady(true)
	if get("/readyz") != 200 {
		t.Fatal("readyz after SetReady(true)")
	}
	h.SetReady(false)
	if get("/readyz") != 503 {
		t.Fatal("readyz after SetReady(false), e.g. during drain")
	}
}

func TestNewServerHasTimeouts(t *testing.T) {
	s := NewServer(":0", http.NotFoundHandler())
	if s.ReadHeaderTimeout == 0 || s.ReadTimeout == 0 || s.WriteTimeout == 0 || s.IdleTimeout == 0 || s.MaxHeaderBytes == 0 {
		t.Fatalf("missing timeouts/limits: %+v", s)
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// In-flight requests must complete when shutdown starts.
func TestServeGracefulShutdown(t *testing.T) {
	addr := freeAddr(t)
	started := make(chan struct{})
	release := make(chan struct{})
	srv := NewServer(addr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = w.Write([]byte("done"))
	}))

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, srv, 5*time.Second, quiet) }()

	var resp *http.Response
	var reqErr error
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		for i := 0; i < 50; i++ { // wait for the listener
			req, _ := http.NewRequestWithContext(context.Background(), "GET", "http://"+addr+"/", nil)
			resp, reqErr = http.DefaultClient.Do(req) //nolint:bodyclose // closed below after the goroutine
			if reqErr == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	<-started
	cancel() // shutdown begins while the request is in flight
	time.Sleep(50 * time.Millisecond)
	close(release)

	<-reqDone
	if reqErr != nil {
		t.Fatalf("in-flight request failed during shutdown: %v", reqErr)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "done" {
		t.Fatalf("body %q", body)
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	d := net.Dialer{Timeout: 200 * time.Millisecond}
	if _, err := d.DialContext(context.Background(), "tcp", addr); err == nil {
		t.Fatal("listener still open after shutdown")
	}
}

func TestServeReportsListenError(t *testing.T) {
	l := listen(t)
	defer func() { _ = l.Close() }()
	srv := NewServer(l.Addr().String(), http.NotFoundHandler())
	if err := Serve(context.Background(), srv, time.Second, quiet); err == nil {
		t.Fatal("expected error for a port in use")
	}
}
