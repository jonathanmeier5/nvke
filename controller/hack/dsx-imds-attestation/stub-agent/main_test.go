// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configv1 "github.com/spiffe/spire-plugin-sdk/proto/spire/service/common/config/v1"
)

// TestFetchHostTokenRequestShape pins the request the shipped plugin makes.
// The metadata mock refuses anything else, so a drift here is a fixture that
// silently stops exercising the endpoint.
func TestFetchHostTokenRequestShape(t *testing.T) {
	var method, path, audience string
	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		audience, header = r.URL.Query().Get("aud"), r.Header.Clone()
		_, _ = w.Write([]byte("a.b.c"))
	}))
	defer srv.Close()

	token, err := fetchHostToken(t.Context(), srv.Client(), srv.URL, "spiffe://example.org/spire/server")
	require.NoError(t, err)
	assert.Equal(t, "a.b.c", token)

	assert.Equal(t, http.MethodGet, method)
	assert.Equal(t, "/latest/meta-data/identity", path)
	assert.Equal(t, "spiffe://example.org/spire/server", audience)
	assert.Equal(t, "true", header.Get("Metadata"))
	assert.Equal(t, "text/plain", header.Get("Accept"))
}

func TestFetchHostToken(t *testing.T) {
	tests := []struct {
		name     string
		audience string
		handler  http.HandlerFunc
		want     string
		wantErr  string
	}{
		{
			name:     "a token is returned verbatim",
			audience: "spiffe://example.org/spire/server",
			handler:  func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("header.body.sig")) },
			want:     "header.body.sig",
		},
		{
			name:     "an empty audience is refused before the request",
			audience: "",
			handler:  func(http.ResponseWriter, *http.Request) { t.Fatal("the endpoint must not be called") },
			wantErr:  "audience is required",
		},
		{
			name:     "a non-200 is an error",
			audience: "spiffe://example.org/spire/server",
			handler:  func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
			wantErr:  "unexpected HTTP status",
		},
		{
			name:     "an empty body is an error",
			audience: "spiffe://example.org/spire/server",
			handler:  func(http.ResponseWriter, *http.Request) {},
			wantErr:  "response is empty",
		},
		{
			// The bound exists so a misbehaving endpoint cannot be turned into
			// an unbounded allocation by the agent that trusts it.
			name:     "an oversized body is refused rather than buffered",
			audience: "spiffe://example.org/spire/server",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(strings.Repeat("x", maxTokenSize+1)))
			},
			wantErr: "exceeds",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(tt.handler)
			defer srv.Close()

			got, err := fetchHostToken(t.Context(), srv.Client(), srv.URL, tt.audience)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestConfigure(t *testing.T) {
	tests := []struct {
		name         string
		hcl          string
		wantEndpoint string
		wantErr      string
	}{
		{
			name:         "endpoint and audience are taken from the configuration",
			hcl:          `endpoint = "http://10.0.0.1:8080"` + "\n" + `audience = "spiffe://example.org/spire/server"`,
			wantEndpoint: "http://10.0.0.1:8080",
		},
		{
			name:         "an absent endpoint falls back to link-local",
			hcl:          `audience = "spiffe://example.org/spire/server"`,
			wantEndpoint: defaultEndpoint,
		},
		{
			name:    "an absent audience is refused",
			hcl:     `endpoint = "http://10.0.0.1:8080"`,
			wantErr: "audience is required",
		},
		{
			name:    "an empty endpoint is refused rather than defaulted",
			hcl:     `endpoint = ""` + "\n" + `audience = "spiffe://example.org/spire/server"`,
			wantErr: "endpoint is required",
		},
		{
			name:    "unparseable configuration is refused",
			hcl:     `endpoint = "unterminated`,
			wantErr: "decode configuration",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &plugin{client: newHTTPClient(requestTimeout)}
			_, err := p.Configure(t.Context(), &configv1.ConfigureRequest{HclConfiguration: tt.hcl})
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, p.config.Load(), "a refused configuration must not be published")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, p.config.Load())
			assert.Equal(t, tt.wantEndpoint, p.config.Load().Endpoint)
		})
	}
}

// TestAidAttestationUnconfigured covers the ordering the SPIRE agent does not
// guarantee: an attestation that arrives before Configure must fail rather
// than dereference a nil snapshot.
func TestAidAttestationUnconfigured(t *testing.T) {
	err := (&plugin{}).AidAttestation(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}
