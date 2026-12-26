package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

func TestEmailServiceDrainWaitsForInFlightOTP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	accepted := make(chan struct{})
	release := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		<-release
		_, _ = conn.Write([]byte("220 localhost ESMTP\r\n"))
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if n == 0 || err != nil {
				return
			}
			line := string(buf[:n])
			switch {
			case strings.Contains(line, "DATA"):
				_, _ = conn.Write([]byte("354 End data\r\n"))
			case strings.Contains(line, "\r\n.\r\n"):
				_, _ = conn.Write([]byte("250 OK\r\n"))
			case strings.Contains(line, "QUIT"):
				_, _ = conn.Write([]byte("221 Bye\r\n"))
				return
			default:
				_, _ = conn.Write([]byte("250 OK\r\n"))
			}
		}
	}()

	host, port, _ := net.SplitHostPort(ln.Addr().String())
	svc := &EmailService{
		host:    host,
		port:    port,
		from:    "noreply@example.com",
		enabled: true,
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	svc.SendOTPCode("user@example.com", "123456")

	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OTP SMTP connection")
	}

	// Drain must respect context deadline while delivery is still blocked.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer shortCancel()
	if err := svc.Drain(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	// Release the blocked SMTP connection; Drain must now complete cleanly.
	close(release)
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer drainCancel()
	if err := svc.Drain(drainCtx); err != nil {
		t.Fatalf("expected Drain to succeed after release, got %v", err)
	}
}

func TestEmailServiceDrainNoPendingReturnsImmediately(t *testing.T) {
	svc := &EmailService{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := svc.Drain(ctx); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	_ = strings.TrimSpace("")
}
