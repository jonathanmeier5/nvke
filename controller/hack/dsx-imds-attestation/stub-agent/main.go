// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command stub-agent stands in for the DSX IMDS SPIRE agent node attestor.
//
// It is not the shipped plugin. NVKR builds that one from
// dsx-ai-factory/nvidia-workload-identity at the commit its catalog pins, and
// only a test running against that artifact can say the shipped binary
// attests. This stub exists so the bootstrap end-to-end suite can exercise
// what NVKE itself owns -- the attestation method recorded on each node, the
// dsx_imds block and checksum in agent.conf, and the SPIRE parent ID the
// controller predicts -- without a second repository in the checkout.
//
// It speaks the same protocol as the shipped plugin: one GET of the metadata
// endpoint, whose body is the attestation payload. The metadata mock and the
// signed token therefore stay in the loop, so the fixture still covers the
// routing that carries a worker's address to the mock intact.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/hashicorp/hcl"
	"github.com/spiffe/spire-plugin-sdk/pluginmain"
	agentv1 "github.com/spiffe/spire-plugin-sdk/proto/spire/plugin/agent/nodeattestor/v1"
	configv1 "github.com/spiffe/spire-plugin-sdk/proto/spire/service/common/config/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// defaultEndpoint is the link-local metadata address, used when the plugin
	// configuration names none.
	defaultEndpoint = "http://169.254.169.254"
	// maxTokenSize bounds the response before it becomes an in-memory payload.
	maxTokenSize = 1 << 20
	// requestTimeout bounds one metadata request.
	requestTimeout = 10 * time.Second
)

type config struct {
	Endpoint string `hcl:"endpoint"`
	Audience string `hcl:"audience"`
}

type plugin struct {
	agentv1.UnimplementedNodeAttestorServer
	configv1.UnimplementedConfigServer

	// Configure and AidAttestation may run concurrently. Publish one immutable
	// snapshot so an RPC never observes a partially updated configuration.
	config atomic.Pointer[config]
	client *http.Client
}

func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		// Reach the configured endpoint directly: a zero Transport has no
		// proxy, which is what the shipped plugin clears the default one for.
		Transport: &http.Transport{},
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (p *plugin) Configure(_ context.Context, req *configv1.ConfigureRequest) (*configv1.ConfigureResponse, error) {
	parsed := &config{Endpoint: defaultEndpoint}
	if err := hcl.Decode(parsed, req.GetHclConfiguration()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "decode configuration: %v", err)
	}
	if parsed.Endpoint == "" {
		return nil, status.Error(codes.InvalidArgument, "endpoint is required")
	}
	if parsed.Audience == "" {
		return nil, status.Error(codes.InvalidArgument, "audience is required")
	}
	p.config.Store(parsed)
	return &configv1.ConfigureResponse{}, nil
}

func (p *plugin) AidAttestation(stream agentv1.NodeAttestor_AidAttestationServer) error {
	current := p.config.Load()
	if current == nil {
		return status.Error(codes.FailedPrecondition, "not configured")
	}
	token, err := fetchHostToken(stream.Context(), p.client, current.Endpoint, current.Audience)
	if err != nil {
		return status.Errorf(codes.Unavailable, "fetch host identity: %v", err)
	}
	return stream.Send(&agentv1.PayloadOrChallengeResponse{
		Data: &agentv1.PayloadOrChallengeResponse_Payload{Payload: []byte(token)},
	})
}

// fetchHostToken reads the host identity token from the metadata endpoint.
func fetchHostToken(ctx context.Context, client *http.Client, endpoint, audience string) (string, error) {
	if client == nil {
		return "", fmt.Errorf("HTTP client is required")
	}
	if audience == "" {
		return "", fmt.Errorf("audience is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("create metadata request: %w", err)
	}
	req.URL.Path = "/latest/meta-data/identity"
	query := req.URL.Query()
	query.Set("aud", audience)
	req.URL.RawQuery = query.Encode()
	req.Header.Set("Metadata", "true")
	req.Header.Set("Accept", "text/plain")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("request host identity: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("request host identity: unexpected HTTP status %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenSize+1))
	if err != nil {
		return "", fmt.Errorf("read host identity: %w", err)
	}
	if len(body) == 0 {
		return "", fmt.Errorf("host identity response is empty")
	}
	if len(body) > maxTokenSize {
		return "", fmt.Errorf("host identity response exceeds %d bytes", maxTokenSize)
	}
	return string(body), nil
}

func main() {
	var logLevel slog.Level
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "log level (debug, info, warn, error)")
	flag.Parse()
	slog.SetLogLoggerLevel(logLevel)

	// One instance serves both: Configure stores the snapshot AidAttestation
	// reads, so two instances would leave the attestor permanently
	// unconfigured. Serve blocks until the SPIRE agent closes the connection.
	p := &plugin{client: newHTTPClient(requestTimeout)}
	pluginmain.Serve(
		agentv1.NodeAttestorPluginServer(p),
		configv1.ConfigServiceServer(p),
	)
}
