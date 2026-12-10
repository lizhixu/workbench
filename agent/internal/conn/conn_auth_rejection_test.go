package conn

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIsAuthRejection(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "plain error", err: errors.New("connection reset"), want: false},
		{name: "unauthenticated", err: status.Error(codes.Unauthenticated, "bad token"), want: true},
		{name: "permission denied", err: status.Error(codes.PermissionDenied, "agent revoked"), want: true},
		{name: "unavailable", err: status.Error(codes.Unavailable, "server restarting"), want: false},
		{name: "internal", err: status.Error(codes.Internal, "boom"), want: false},
		{name: "registration rejected", err: errRegistrationRejected, want: true},
		{
			name: "wrapped registration rejected",
			err:  fmt.Errorf("connect: %w", fmt.Errorf("register: %w", errRegistrationRejected)),
			want: true,
		},
		{
			name: "one-layer wrapped unauthenticated",
			err:  fmt.Errorf("recv register: %w", status.Error(codes.Unauthenticated, "token rejected")),
			want: true,
		},
		{
			name: "multi-layer wrapped permission denied",
			err: fmt.Errorf("connect: %w",
				fmt.Errorf("open stream: %w", status.Error(codes.PermissionDenied, "forbidden"))),
			want: true,
		},
		{
			name: "wrapped unavailable",
			err:  fmt.Errorf("connect: %w", status.Error(codes.Unavailable, "unreachable")),
			want: false,
		},
		{
			name: "wrapped plain error",
			err:  fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", errors.New("io error"))),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isAuthRejection(tt.err); got != tt.want {
				t.Fatalf("isAuthRejection(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestRetryBackoffCapsAuthRejections(t *testing.T) {
	d := &Dialer{}
	firstAttempt := d.backoff(0)
	maxBackoff := d.backoff(maxBackoffAttempt)

	if maxBackoff < 60*time.Second || maxBackoff >= 61*time.Second {
		t.Fatalf("max backoff = %v, want about 60s", maxBackoff)
	}
	if maxBackoff <= firstAttempt {
		t.Fatalf("max backoff %v is not above first-attempt backoff %v", maxBackoff, firstAttempt)
	}

	tests := []struct {
		name string
		err  error
		want time.Duration
	}{
		{name: "unauthenticated jumps to cap", err: status.Error(codes.Unauthenticated, "bad token"), want: maxBackoff},
		{name: "permission denied jumps to cap", err: status.Error(codes.PermissionDenied, "forbidden"), want: maxBackoff},
		{name: "registration rejected jumps to cap", err: errRegistrationRejected, want: maxBackoff},
		{name: "unavailable keeps exponential backoff", err: status.Error(codes.Unavailable, "down"), want: firstAttempt},
		{name: "plain error keeps exponential backoff", err: errors.New("io error"), want: firstAttempt},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := d.retryBackoff(tt.err, 0); got != tt.want {
				t.Fatalf("retryBackoff(%v, 0) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}

	if got := d.retryBackoff(status.Error(codes.Unauthenticated, "bad token"), 3); got != maxBackoff {
		t.Fatalf("retryBackoff(unauthenticated, 3) = %v, want cap %v", got, maxBackoff)
	}
	if got := d.retryBackoff(errors.New("io error"), 3); got != d.backoff(3) {
		t.Fatalf("retryBackoff(plain, 3) = %v, want %v", got, d.backoff(3))
	}
}
