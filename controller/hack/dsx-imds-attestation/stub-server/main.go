// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command stub-server stands in for the DSX IMDS SPIRE server node attestor.
//
// It is not the shipped plugin, and the DSX identity plane is not NVKE's to
// ship: nothing in an NVKE release contains a server-side attestor. This stub
// closes the loop for the bootstrap end-to-end suite so the SPIRE agent ID a
// worker lands on can be asserted.
//
// It verifies the token rather than trusting it. A stub that accepted any
// payload would pass whatever the agent sent, including nothing, and the
// suite's assertion on the agent ID would prove only that the fixture ran.
// Signature, issuer, audience and expiry are all checked against the metadata
// mock's published JWKS, and the agent ID is derived the way the shipped
// plugin derives it.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/hashicorp/hcl"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/spire-plugin-sdk/pluginmain"
	serverv1 "github.com/spiffe/spire-plugin-sdk/proto/spire/plugin/server/nodeattestor/v1"
	configv1 "github.com/spiffe/spire-plugin-sdk/proto/spire/service/common/config/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// jwksRequestTimeout bounds one fetch of the signing keys.
	jwksRequestTimeout = 10 * time.Second
	// jwksCacheTTL is how long a fetched key set is reused. A key the set does
	// not carry forces an immediate refetch regardless, so this only bounds how
	// long a withdrawn key stays accepted.
	jwksCacheTTL = 5 * time.Minute
)

// subjectPath is the resource shape the shipped plugin admits by default.
var subjectPath = regexp.MustCompile(`^/(bm|vm)/([^/]+)(?:/role/[^/]+)?$`)

// signatureAlgorithms are the asymmetric algorithms a public key set can
// verify. Listing them explicitly is what stops a token selecting "none" or an
// HMAC algorithm and being verified against the key material as a shared secret.
func signatureAlgorithms() []jose.SignatureAlgorithm {
	return []jose.SignatureAlgorithm{
		jose.RS256, jose.RS384, jose.RS512,
		jose.ES256, jose.ES384, jose.ES512,
		jose.PS256, jose.PS384, jose.PS512,
		jose.EdDSA,
	}
}

type config struct {
	JWKSURL  string `hcl:"jwks_url"`
	Issuer   string `hcl:"issuer"`
	Audience string `hcl:"audience"`
}

type verifier struct {
	config      config
	trustDomain spiffeid.TrustDomain
	client      *http.Client

	mu        sync.Mutex
	keys      *jose.JSONWebKeySet
	fetchedAt time.Time
}

type plugin struct {
	serverv1.UnimplementedNodeAttestorServer
	configv1.UnimplementedConfigServer

	// Configure and Attest may run concurrently. Guard the whole verifier so an
	// in-flight attestation keeps one consistent trust configuration.
	mu       sync.RWMutex
	verifier *verifier
}

func (p *plugin) Configure(_ context.Context, req *configv1.ConfigureRequest) (*configv1.ConfigureResponse, error) {
	parsed := new(config)
	if err := hcl.Decode(parsed, req.GetHclConfiguration()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "decode configuration: %v", err)
	}
	switch {
	case parsed.JWKSURL == "":
		return nil, status.Error(codes.InvalidArgument, "jwks_url is required")
	case parsed.Issuer == "":
		return nil, status.Error(codes.InvalidArgument, "issuer is required")
	case parsed.Audience == "":
		return nil, status.Error(codes.InvalidArgument, "audience is required")
	}
	core := req.GetCoreConfiguration()
	if core == nil {
		return nil, status.Error(codes.InvalidArgument, "core configuration is missing the trust domain")
	}
	trustDomain, err := spiffeid.TrustDomainFromString(core.GetTrustDomain())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid trust domain: %v", err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.verifier = &verifier{
		config:      *parsed,
		trustDomain: trustDomain,
		client:      &http.Client{Timeout: jwksRequestTimeout},
	}
	return &configv1.ConfigureResponse{}, nil
}

func (p *plugin) Attest(stream serverv1.NodeAttestor_AttestServer) error {
	p.mu.RLock()
	v := p.verifier
	p.mu.RUnlock()
	if v == nil {
		return status.Error(codes.FailedPrecondition, "not configured")
	}

	req, err := stream.Recv()
	if err != nil {
		return err
	}
	payload := req.GetPayload()
	if len(payload) == 0 {
		return status.Error(codes.InvalidArgument, "attestation payload is required")
	}
	agentID, err := v.verify(stream.Context(), string(payload))
	if err != nil {
		return status.Errorf(codes.Unauthenticated, "invalid host identity: %v", err)
	}
	return stream.Send(&serverv1.AttestResponse{
		Response: &serverv1.AttestResponse_AgentAttributes{
			AgentAttributes: &serverv1.AgentAttributes{
				SpiffeId:    agentID.String(),
				CanReattest: true,
			},
		},
	})
}

// verify checks the host identity token and returns the SPIRE agent ID the
// node attests as.
func (v *verifier) verify(ctx context.Context, raw string) (spiffeid.ID, error) {
	token, err := jwt.ParseSigned(raw, signatureAlgorithms())
	if err != nil {
		return spiffeid.ID{}, fmt.Errorf("parse attestation token: %w", err)
	}

	var claims jwt.Claims
	if err := v.claims(ctx, token, &claims); err != nil {
		return spiffeid.ID{}, err
	}
	// Expiry is required: a token without one never expires. jwt.Expected.Time
	// checks nbf and exp when they are present, so this is the missing half.
	if claims.Expiry == nil {
		return spiffeid.ID{}, fmt.Errorf("attestation token has no expiry")
	}
	if err := claims.Validate(jwt.Expected{
		Issuer:      v.config.Issuer,
		AnyAudience: jwt.Audience{v.config.Audience},
		Time:        time.Now(),
	}); err != nil {
		return spiffeid.ID{}, fmt.Errorf("validate attestation token: %w", err)
	}
	return v.agentID(claims.Subject)
}

// claims verifies the token's signature against the published key set and
// unmarshals it. A key ID the cache does not carry refetches once, so a
// rotated signing key is picked up without waiting out the TTL.
func (v *verifier) claims(ctx context.Context, token *jwt.JSONWebToken, out *jwt.Claims) error {
	keys, err := v.signingKeys(ctx, false)
	if err != nil {
		return err
	}
	if err := token.Claims(keys, out); err != nil {
		keys, refreshErr := v.signingKeys(ctx, true)
		if refreshErr != nil {
			return fmt.Errorf("verify attestation token: %w", err)
		}
		if err := token.Claims(keys, out); err != nil {
			return fmt.Errorf("verify attestation token: %w", err)
		}
	}
	return nil
}

func (v *verifier) signingKeys(ctx context.Context, force bool) (*jose.JSONWebKeySet, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !force && v.keys != nil && time.Since(v.fetchedAt) < jwksCacheTTL {
		return v.keys, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.config.JWKSURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("create JWKS request: %w", err)
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch JWKS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch JWKS: unexpected HTTP status %s", resp.Status)
	}
	keys := new(jose.JSONWebKeySet)
	if err := json.NewDecoder(resp.Body).Decode(keys); err != nil {
		return nil, fmt.Errorf("decode JWKS: %w", err)
	}
	if len(keys.Keys) == 0 {
		return nil, fmt.Errorf("JWKS carries no keys")
	}
	v.keys, v.fetchedAt = keys, time.Now()
	return keys, nil
}

// agentID derives the SPIRE agent ID from the token subject, which is a DSX
// identity such as spiffe://operator-1.ds9.dsx.nvid.id/bm/host-0123456789abcdef.
func (v *verifier) agentID(subject string) (spiffeid.ID, error) {
	id, err := spiffeid.FromString(subject)
	if err != nil {
		return spiffeid.ID{}, fmt.Errorf("parse host subject: %w", err)
	}
	// operator-1.ds9.dsx.nvid.id becomes [operator-1, ds9, dsx, nvid.id].
	labels := strings.SplitN(id.TrustDomain().Name(), ".", 4)
	if len(labels) != 4 {
		return spiffeid.ID{}, fmt.Errorf("invalid DSX trust domain %q", id.TrustDomain().Name())
	}
	match := subjectPath.FindStringSubmatch(id.Path())
	if match == nil {
		return spiffeid.ID{}, fmt.Errorf("attestation subject path %q is not a DSX resource", id.Path())
	}
	tenant, resourceType, resourceID := labels[0], match[1], match[2]
	agentID, err := spiffeid.FromSegments(v.trustDomain,
		"spire", "agent", "dsx_imds", "tenant", tenant, resourceType, resourceID)
	if err != nil {
		return spiffeid.ID{}, fmt.Errorf("build host agent ID: %w", err)
	}
	return agentID, nil
}

func main() {
	var logLevel slog.Level
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "log level (debug, info, warn, error)")
	flag.Parse()
	slog.SetLogLoggerLevel(logLevel)

	// One instance serves both, so Attest reads what Configure stored.
	p := new(plugin)
	pluginmain.Serve(
		serverv1.NodeAttestorPluginServer(p),
		configv1.ConfigServiceServer(p),
	)
}
