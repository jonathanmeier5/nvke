// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	configv1 "github.com/spiffe/spire-plugin-sdk/proto/spire/service/common/config/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testIssuer      = "https://ds9.dsx.nvid.id"
	testAudience    = "spiffe://nvke.local/spire/server"
	testTrustDomain = "nvke.local"
	testSubject     = "spiffe://operator-1.ds9.dsx.nvid.id/bm/host-fc9326b8f913fe04"
)

// signingFixture is a metadata endpoint's key: it signs tokens and publishes
// the matching JWKS, the way the attestation mock does.
type signingFixture struct {
	signer    jose.Signer
	publicKey jose.JSONWebKey
	requests  atomic.Int64
	url       string
}

func newSigningFixture(t *testing.T) *signingFixture {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	public := jose.JSONWebKey{Key: &key.PublicKey, Algorithm: string(jose.ES256), Use: "sig"}
	thumbprint, err := public.Thumbprint(crypto.SHA256)
	require.NoError(t, err)
	public.KeyID = base64.RawURLEncoding.EncodeToString(thumbprint)

	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.ES256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader(jose.HeaderKey("kid"), public.KeyID),
	)
	require.NoError(t, err)

	f := &signingFixture{signer: signer, publicKey: public}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.requests.Add(1)
		// Not require: a failed assertion in a handler goroutine cannot stop
		// the test, so report it through the response the verifier reads.
		if err := json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{f.publicKey}}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *signingFixture) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	token, err := jwt.Signed(f.signer).Claims(claims).Serialize()
	require.NoError(t, err)
	return token
}

func validClaims() map[string]any {
	now := time.Now()
	return map[string]any{
		"aud": testAudience,
		"exp": now.Add(5 * time.Minute).Unix(),
		"iat": now.Unix(),
		"iss": testIssuer,
		"sub": testSubject,
	}
}

func newVerifier(t *testing.T, jwksURL string) *verifier {
	t.Helper()
	td, err := spiffeid.TrustDomainFromString(testTrustDomain)
	require.NoError(t, err)
	return &verifier{
		config:      config{JWKSURL: jwksURL, Issuer: testIssuer, Audience: testAudience},
		trustDomain: td,
		client:      &http.Client{Timeout: jwksRequestTimeout},
	}
}

func TestVerify(t *testing.T) {
	tests := []struct {
		name    string
		claims  func() map[string]any
		want    string
		wantErr string
	}{
		{
			name:   "a valid token yields the dsx_imds agent ID",
			claims: validClaims,
			want:   "spiffe://nvke.local/spire/agent/dsx_imds/tenant/operator-1/bm/host-fc9326b8f913fe04",
		},
		{
			name: "a vm resource keeps its type",
			claims: func() map[string]any {
				c := validClaims()
				c["sub"] = "spiffe://operator-1.ds9.dsx.nvid.id/vm/guest-7"
				return c
			},
			want: "spiffe://nvke.local/spire/agent/dsx_imds/tenant/operator-1/vm/guest-7",
		},
		{
			name: "a role suffix does not change the resource ID",
			claims: func() map[string]any {
				c := validClaims()
				c["sub"] = "spiffe://operator-1.ds9.dsx.nvid.id/bm/host-1/role/worker"
				return c
			},
			want: "spiffe://nvke.local/spire/agent/dsx_imds/tenant/operator-1/bm/host-1",
		},
		{
			name: "another issuer is refused",
			claims: func() map[string]any {
				c := validClaims()
				c["iss"] = "https://attacker.example"
				return c
			},
			wantErr: "validate attestation token",
		},
		{
			name: "a token minted for another audience is refused",
			claims: func() map[string]any {
				c := validClaims()
				c["aud"] = "spiffe://nvke.local/spire/agent"
				return c
			},
			wantErr: "validate attestation token",
		},
		{
			name: "an expired token is refused",
			claims: func() map[string]any {
				c := validClaims()
				c["exp"] = time.Now().Add(-time.Minute).Unix()
				return c
			},
			wantErr: "validate attestation token",
		},
		{
			// Without this a token that never expires is accepted forever,
			// which is the whole point of attesting against a fresh one.
			name: "a token with no expiry is refused",
			claims: func() map[string]any {
				c := validClaims()
				delete(c, "exp")
				return c
			},
			wantErr: "no expiry",
		},
		{
			name: "a subject outside the DSX resource shape is refused",
			claims: func() map[string]any {
				c := validClaims()
				c["sub"] = "spiffe://operator-1.ds9.dsx.nvid.id/workload/anything"
				return c
			},
			wantErr: "not a DSX resource",
		},
		{
			name: "a trust domain that is not a DSX domain is refused",
			claims: func() map[string]any {
				c := validClaims()
				c["sub"] = "spiffe://example.org/bm/host-1"
				return c
			},
			wantErr: "invalid DSX trust domain",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSigningFixture(t)
			v := newVerifier(t, f.url)

			got, err := v.verify(t.Context(), f.sign(t, tt.claims()))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.String())
		})
	}
}

// TestVerifyRejectsAnotherKey is the case that decides whether this stub is
// worth having: a token signed by a key the endpoint never published must not
// attest, or the fixture would accept anything the agent sent.
func TestVerifyRejectsAnotherKey(t *testing.T) {
	published := newSigningFixture(t)
	attacker := newSigningFixture(t)
	v := newVerifier(t, published.url)

	_, err := v.verify(t.Context(), attacker.sign(t, validClaims()))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "verify attestation token")
}

func TestVerifyRejectsGarbage(t *testing.T) {
	f := newSigningFixture(t)
	v := newVerifier(t, f.url)

	_, err := v.verify(t.Context(), "not-a-token")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parse attestation token")
}

// TestSigningKeysAreCached keeps the SPIRE server from fetching the key set
// once per attestation, and proves the refetch on an unknown key ID is not
// happening on the happy path.
func TestSigningKeysAreCached(t *testing.T) {
	f := newSigningFixture(t)
	v := newVerifier(t, f.url)

	for range 3 {
		_, err := v.verify(t.Context(), f.sign(t, validClaims()))
		require.NoError(t, err)
	}
	assert.Equal(t, int64(1), f.requests.Load())
}

// TestSigningKeysRefetchOnUnknownKey covers rotation: a token signed by a key
// minted after the cache was filled must attest without waiting out the TTL.
func TestSigningKeysRefetchOnUnknownKey(t *testing.T) {
	f := newSigningFixture(t)
	v := newVerifier(t, f.url)

	_, err := v.verify(t.Context(), f.sign(t, validClaims()))
	require.NoError(t, err)

	rotated := newSigningFixture(t)
	f.signer, f.publicKey = rotated.signer, rotated.publicKey

	_, err = v.verify(t.Context(), f.sign(t, validClaims()))
	require.NoError(t, err)
	assert.Equal(t, int64(2), f.requests.Load())
}

func TestConfigure(t *testing.T) {
	core := &configv1.CoreConfiguration{TrustDomain: testTrustDomain}
	valid := `jwks_url = "http://mock/.well-known/jwks.json"` + "\n" +
		`issuer = "` + testIssuer + `"` + "\n" +
		`audience = "` + testAudience + `"`

	tests := []struct {
		name    string
		hcl     string
		core    *configv1.CoreConfiguration
		wantErr string
	}{
		{name: "a complete configuration is accepted", hcl: valid, core: core},
		{
			name:    "an absent jwks_url is refused",
			hcl:     `issuer = "` + testIssuer + `"` + "\n" + `audience = "` + testAudience + `"`,
			core:    core,
			wantErr: "jwks_url is required",
		},
		{
			name:    "an absent issuer is refused",
			hcl:     `jwks_url = "http://mock/jwks"` + "\n" + `audience = "` + testAudience + `"`,
			core:    core,
			wantErr: "issuer is required",
		},
		{
			name:    "an absent audience is refused",
			hcl:     `jwks_url = "http://mock/jwks"` + "\n" + `issuer = "` + testIssuer + `"`,
			core:    core,
			wantErr: "audience is required",
		},
		{
			name:    "a missing core configuration is refused",
			hcl:     valid,
			core:    nil,
			wantErr: "trust domain",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := new(plugin)
			_, err := p.Configure(t.Context(), &configv1.ConfigureRequest{
				HclConfiguration: tt.hcl, CoreConfiguration: tt.core,
			})
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, p.verifier, "a refused configuration must not be published")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, p.verifier)
			assert.Equal(t, testTrustDomain, p.verifier.trustDomain.Name())
		})
	}
}

func TestAttestUnconfigured(t *testing.T) {
	err := (&plugin{}).Attest(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}
