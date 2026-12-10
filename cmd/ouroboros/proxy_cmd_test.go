package main

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	proxyTestLoopback = "127.0.0.1"
	proxyTestDeadline = 3 * time.Second
	proxyTestPoll     = 20 * time.Millisecond
)

func freeLoopbackPort(t *testing.T) int {
	t.Helper()

	listener, err := net.Listen("tcp", proxyTestLoopback+":0") //nolint:noctx // tests use the simple form
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}

	port := listener.Addr().(*net.TCPAddr).Port

	_ = listener.Close()

	return port
}

// TestRunProxy_RelaysExtraPorts pins the wiring from --extra-ports to the
// proxy server: a connection on the extra port must reach the backend on the
// paired port with a PROXY header. The HTTP target port is a dead one, so a
// listener relaying there instead never delivers the header.
func TestRunProxy_RelaysExtraPorts(t *testing.T) {
	t.Parallel()

	backend, listenErr := net.Listen("tcp", proxyTestLoopback+":0") //nolint:noctx // tests use the simple form
	if listenErr != nil {
		t.Fatalf("listen backend: %v", listenErr)
	}

	t.Cleanup(func() { _ = backend.Close() })

	headers := make(chan string, 1)

	go func() {
		conn, acceptErr := backend.Accept()
		if acceptErr != nil {
			return
		}

		defer func() { _ = conn.Close() }()

		line, _ := bufio.NewReader(conn).ReadString('\n')
		headers <- line
	}()

	backendPort := backend.Addr().(*net.TCPAddr).Port
	extraPort := freeLoopbackPort(t)
	deadHTTPPort := freeLoopbackPort(t)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		defer close(done)

		done <- runProxy(ctx, slog.New(slog.DiscardHandler), []string{
			"--listen-http=" + proxyTestLoopback + ":0",
			"--listen-https=",
			"--listen-health=",
			"--target-host=" + proxyTestLoopback,
			"--target-http-port=" + strconv.Itoa(deadHTTPPort),
			"--extra-ports=" + strconv.Itoa(extraPort) + ":" + strconv.Itoa(backendPort),
		})
	}()

	t.Cleanup(func() {
		cancel()

		select {
		case <-done:
		case <-time.After(proxyTestDeadline):
			t.Error("runProxy did not return after cancel")
		}
	})

	extraAddr := net.JoinHostPort(proxyTestLoopback, strconv.Itoa(extraPort))
	deadline := time.Now().Add(proxyTestDeadline)

	var dialer net.Dialer

	for {
		select {
		case runErr := <-done:
			t.Fatalf("runProxy returned before the extra port accepted: %v", runErr)
		default:
		}

		conn, dialErr := dialer.DialContext(ctx, "tcp", extraAddr)
		if dialErr == nil {
			defer func() { _ = conn.Close() }()

			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("extra port %s never accepted: %v", extraAddr, dialErr)
		}

		time.Sleep(proxyTestPoll)
	}

	select {
	case header := <-headers:
		if !strings.HasPrefix(header, "PROXY TCP4 ") {
			t.Errorf("backend got %q, want a PROXY v1 header", header)
		}
	case <-time.After(proxyTestDeadline):
		t.Fatal("backend on the extra port's target never received a PROXY header")
	}
}
