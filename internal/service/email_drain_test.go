package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// A login code being sent holds Drain until it is done, or until the
// shutdown deadline.
func TestDrainWaitsForEmailsUnderWay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted, release := make(chan struct{}), make(chan struct{})
	var delivered atomic.Bool
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		<-release
		fmt.Fprint(conn, "220 test ESMTP\r\n")
		inData := false
		for lines := bufio.NewScanner(conn); lines.Scan(); {
			switch line := lines.Text(); {
			case inData && line != ".":
			case inData:
				inData = false
				delivered.Store(true)
				fmt.Fprint(conn, "250 OK\r\n")
			case line == "DATA":
				inData = true
				fmt.Fprint(conn, "354 go on\r\n")
			case line == "QUIT":
				fmt.Fprint(conn, "221 bye\r\n")
				return
			default:
				fmt.Fprint(conn, "250 OK\r\n")
			}
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	s := &EmailService{host: host, port: port, from: "noreply@example.com", enabled: true,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s.SendOTPCode("user@example.com", "123456")
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the email was never sent")
	}

	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.Drain(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain with an email under way = %v, want the deadline", err)
	}
	close(release)
	long, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Drain(long); err != nil {
		t.Fatalf("drain once the server answers: %v", err)
	}
	if !delivered.Load() {
		t.Fatal("drain returned before the email was delivered")
	}
	if s.background(func() { t.Error("a send started after Drain") }) {
		t.Fatal("a send was accepted after Drain")
	}
}

// An email a background job asks for once Drain has begun is queued for
// the next start.
func TestEmailAfterDrainIsQueued(t *testing.T) {
	st := openNotifyStore(t)
	ctx := context.Background()
	to := "drain-" + time.Now().Format("150405.000000") + "@example.com"
	t.Cleanup(func() { _, _ = st.DB.NewRaw("DELETE FROM email_queue WHERE to_addr = ?", to).Exec(ctx) })
	s := NewEmailService("", "", "", "", "", slog.Default(), st)
	if err := s.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	s.sendAsync(to, "subject", "body")
	var n int
	if err := st.DB.NewRaw("SELECT count(*) FROM email_queue WHERE to_addr = ? AND status = 'pending'", to).Scan(ctx, &n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("%d emails queued, want 1", n)
	}
}
