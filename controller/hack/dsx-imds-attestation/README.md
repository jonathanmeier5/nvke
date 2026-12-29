# DSX IMDS node-attestation fixture

This directory contains the built-in NVKE Tilt provider for local `dsx_imds`
node attestation, and the same fixture the bootstrap end-to-end suite uses. It
owns the local IMDS and JWKS mock and **stub** SPIRE attestor plugins.

## The plugins here are stubs

`stub-agent/` and `stub-server/` are not the shipped plugins. The shipped agent
comes from
[NVIDIA Workload Identity](https://github.com/dsx-ai-factory/nvidia-workload-identity),
which NVKR builds at the commit its catalog pins and bakes into the node disk
images; the server plugin belongs to the DSX identity plane and ships in no
NVKE release at all.

Stubs are what let this fixture run from one checkout, on every pull request.
What each side is worth:

| | Covered here | Not covered here |
|---|---|---|
| NVKE wiring | the attestation method recorded on each node, the `dsx_imds` block and checksum in `agent.conf`, the SPIRE parent ID the controller predicts, routing that keeps a worker's address intact to the mock | — |
| Shipped agent | — | that the real binary loads under `spire-agent` and attests. Only a test against the NVKR-built artifact can say that. |

The stub agent speaks the shipped protocol exactly: one GET of the metadata
endpoint, whose body is the payload. The stub server verifies the token rather
than trusting it -- signature against the mock's published JWKS, issuer,
audience and expiry -- and derives the agent ID the way the shipped plugin
does. A stub that accepted any payload would make the suite's assertion on the
agent ID prove only that the fixture ran.

## Tilt

Enable the provider in `tilt_config.json`. No second checkout is needed:

```json
{
  "providers": [
    "capi_core",
    "bgp-containers",
    "capd",
    "nico",
    "dsx-imds-attestation"
  ],
  "node_image_attestation_method": "dsxImds"
}
```

The provider builds both stub plugins, installs the agent plugin in the local CAPD
node image, deploys this fixture, configures the server plugin through the
SPIRE chart, and configures CWE's new-node attestation default and
metadata endpoint. Tilt's default attestation mode remains unchanged unless
the provider is enabled.

To exercise node-agent TLS/JWT too, add `dsx-identity-exchange` to the provider
list and set `site_controller_vip` to the management Kind node's IP reachable
from CAPD nodes. The exchange fixture validates the agent's SPIRE JWT-SVID for
`nvke-controller` and maps
`spiffe://<local-trust-domain>/tenant/nke/service/node-agent/bm/<node-UUID>` to
`spiffe://nke.capd.node-agent.nvid.id/bm/<same-node-UUID>`. The provider then
configures CWE to verify the fixture's ES256 JWTs and injects its HTTPS exchange
URL into node-agent bootstrap. Tilt installs the fixture's public CA in the
local node image so the agent verifies that endpoint's certificate.

Set `node_agent_source_dir` to an NVKE `agent/` checkout to build a specific
agent branch into the node image. This is useful for testing an agent PR without
changing the controller worktree. The option is local-only and does not affect
production node images.

For the full external-mTLS plus TLS/JWT path, set `dsx_imds_external_mtls` to
`true` alongside both providers. Tilt asks cert-manager to issue a test-only
controller client certificate with URI SAN `urn:nvidia:nke:controller`, waits
for its Secret, and enables `nodeAgent.externalMTLS` in CWE. Use an agent build
at 0.3.0 or later, which reads `--nvke-controller-client-ca-bundle`; the controller writes this CA
bundle and flag into the generated node bootstrap files.
