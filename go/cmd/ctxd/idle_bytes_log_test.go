package main

import (
	"bufio"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// idleBytesSink collects the log lines of the test; the transport writes on a
// goroutine of its own.
type idleBytesSink struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (s *idleBytesSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *idleBytesSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// TestIdleBytesOfABackendStayOutOfTheLog: a backend that writes on the
// kept-alive connection after its answer makes Go's own HTTP client log the
// first bytes of it. Through the daemon's logger the line is there, the bytes
// are not (issue #574, point 13). The transport, the log package's route into
// slog and the handler are the production ones.
func TestIdleBytesOfABackendStayOutOfTheLog(t *testing.T) {
	const secret = `password=idle-574"; err=quoted`
	sink := &idleBytesSink{}
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(daemonLogger(sink))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	idle := make(chan struct{}) // the client has read the answer: the connection is idle
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		<-idle
		_, _ = io.WriteString(conn, secret)
		_, _ = io.Copy(io.Discard, conn) // until the client closes the broken connection
	}()

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	close(idle)

	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(sink.String(), "Unsolicited response"); {
		if time.Now().After(deadline) {
			t.Fatal("the transport logged nothing: the test does not reach its line")
		}
		time.Sleep(5 * time.Millisecond)
	}
	line := sink.String()
	if strings.Contains(line, "idle-574") || strings.Contains(line, "quoted") {
		t.Errorf("the log carries the backend's bytes: %s", line)
	}
	if !strings.Contains(line, "starting with [withheld]; err=") {
		t.Errorf("the line lost the event or the transport's error: %s", line)
	}
}
