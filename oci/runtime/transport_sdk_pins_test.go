// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"

	"github.com/eshu-hq/eshu-sdk/collector/transport"
)

// TestSDKTransientAndFailureClassKeepTheCopiedContract pins which
// connection-level errors count as transient and the bounded class names the
// runtime logs. A bare decoder EOF is a content problem, not a dropped
// connection, and a cancelled parent context is never retried.
func TestSDKTransientAndFailureClassKeepTheCopiedContract(t *testing.T) {
	t.Parallel()

	dial := func(errno syscall.Errno) error {
		return &url.Error{Op: "Get", URL: "https://secret.internal.example/x", Err: &net.OpError{
			Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", errno),
		}}
	}
	for name, tc := range map[string]struct {
		err       error
		transient bool
		class     string
	}{
		"refused":            {dial(syscall.ECONNREFUSED), true, "refused"},
		"reset":              {dial(syscall.ECONNRESET), true, "reset"},
		"broken pipe":        {dial(syscall.EPIPE), true, "reset"},
		"host unreachable":   {dial(syscall.EHOSTUNREACH), true, "unreachable"},
		"timeout errno":      {dial(syscall.ETIMEDOUT), true, "timeout"},
		"unexpected eof":     {fmt.Errorf("decode: %w", io.ErrUnexpectedEOF), true, "eof"},
		"closed before resp": {&url.Error{Op: "Get", Err: io.EOF}, true, "eof"},
		"dns temporary":      {&net.DNSError{IsTemporary: true}, true, "dns"},
		"bare decoder eof":   {fmt.Errorf("decode: %w", io.EOF), false, "eof"},
		"dns not found":      {&net.DNSError{IsNotFound: true}, false, "dns"},
		"plain":              {errors.New("boom"), false, "other"},
		"nil":                {nil, false, "other"},
	} {
		if got := transport.IsTransientTransportError(context.Background(), tc.err); got != tc.transient {
			t.Errorf("%s: IsTransientTransportError() = %v, want %v", name, got, tc.transient)
		}
		got := transport.TransportFailureClass(tc.err)
		if got != tc.class {
			t.Errorf("%s: TransportFailureClass() = %q, want %q", name, got, tc.class)
		}
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if transport.IsTransientTransportError(cancelled, dial(syscall.ECONNRESET)) {
		t.Error("a cancelled parent context must never classify as transient")
	}
	if transport.MaxConsecutiveTransportFailures != 20 {
		t.Errorf("MaxConsecutiveTransportFailures = %d, want 20", transport.MaxConsecutiveTransportFailures)
	}
}
