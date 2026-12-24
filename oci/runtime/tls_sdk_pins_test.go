// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-sdk/collector/transport"
)

// TestSDKTLSTrustPostureMatchesTheCopiedHelper pins the shared trust helper
// the registry clients build their HTTP client from: mode resolution, the
// refusal to combine a CA with skip-verify, and the TLS 1.2 floor.
func TestSDKTLSTrustPostureMatchesTheCopiedHelper(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		options transport.TLSOptions
		want    transport.TLSMode
	}{
		"default":            {transport.TLSOptions{}, transport.TLSModeSystem},
		"ca path":            {transport.TLSOptions{CACertPath: "/tmp/ca.pem"}, transport.TLSModeCustomCA},
		"ca pem":             {transport.TLSOptions{CACertPEM: []byte("x")}, transport.TLSModeCustomCA},
		"skip verify":        {transport.TLSOptions{InsecureSkipVerify: true}, transport.TLSModeInsecureSkipVerify},
		"ca beats skip flag": {transport.TLSOptions{CACertPath: "/tmp/ca.pem", InsecureSkipVerify: true}, transport.TLSModeCustomCA},
	} {
		if got := tc.options.Mode(); got != tc.want {
			t.Errorf("%s: Mode() = %q, want %q", name, got, tc.want)
		}
	}

	if _, _, err := transport.HTTPClientWithTLS(time.Second, transport.TLSOptions{CACertPEM: []byte("x"), InsecureSkipVerify: true}); err == nil {
		t.Error("a custom CA combined with skip-verify must be refused")
	}
	if _, _, err := transport.HTTPClientWithTLS(time.Second, transport.TLSOptions{CACertPath: "/no/such/ca.pem"}); err == nil {
		t.Error("an unreadable CA path must fail, not fall back to system trust")
	}

	client, mode, err := transport.HTTPClientWithTLS(time.Second, transport.TLSOptions{InsecureSkipVerify: true})
	if err != nil || mode != transport.TLSModeInsecureSkipVerify {
		t.Fatalf("skip-verify client = %v, %q", err, mode)
	}
	httpTransport, ok := client.Transport.(*http.Transport)
	if !ok || httpTransport.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("client transport = %T, want an *http.Transport with a TLS 1.2 floor", client.Transport)
	}

	plain, mode, err := transport.HTTPClientWithTLS(0, transport.TLSOptions{})
	if err != nil || mode != transport.TLSModeSystem || plain.Transport != nil || plain.Timeout != transport.DefaultHTTPClient(0).Timeout {
		t.Fatalf("default client = %+v, %q, %v, want the plain system-trust client", plain, mode, err)
	}
}

// TestSDKCustomCATrustsOnlyWhenConfigured proves a private-CA TLS server is
// refused under system trust and accepted once its certificate is supplied.
func TestSDKCustomCATrustsOnlyWhenConfigured(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	system, _, err := transport.HTTPClientWithTLS(5*time.Second, transport.TLSOptions{})
	if err != nil {
		t.Fatalf("system client error = %v", err)
	}
	if response, err := system.Get(server.URL); err == nil {
		_ = response.Body.Close()
		t.Fatal("system trust accepted a private-CA server")
	}

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	trusted, mode, err := transport.HTTPClientWithTLS(5*time.Second, transport.TLSOptions{CACertPEM: caPEM})
	if err != nil || mode != transport.TLSModeCustomCA {
		t.Fatalf("custom CA client = %v, %q", err, mode)
	}
	response, err := trusted.Get(server.URL)
	if err != nil {
		t.Fatalf("custom CA client request error = %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusNoContent)
	}
}
