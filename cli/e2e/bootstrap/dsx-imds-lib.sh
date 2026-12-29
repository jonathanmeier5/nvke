#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# The dsx_imds node-attestation fixture for stage 6, which makes the worker
# pool the self-adopt flow creates attest with dsx_imds instead of TPM.
# Source it; it defines functions only.
#
# The caller sets REPO_ROOT, CLI_DIR, GO, SIM_STATE_DIR, SPIRE_TRUST_DOMAIN,
# DSX_IMDS_FIXTURE_DIR and DSX_IMDS_NODE_IMAGE, and defines log, fail and
# dockerhub_build_args.
#
# Both attestor plugins are stubs built from this repository, not the shipped
# ones: see controller/hack/dsx-imds-attestation/README.md. What they stand in
# for, and what covers the real agent instead, is recorded there.
#
# Five pieces have to agree for a worker to attest:
#
#   1. the agent plugin, baked into the worker node image with its checksum in
#      /etc/spire-agent/spire-agent.env;
#   2. the server plugin, which the SPIRE chart loads from an image;
#   3. the IMDS mock, which signs the host identity the agent presents;
#   4. the controller, which pins dsxImds onto every node it creates and
#      predicts the SPIRE parent ID the server will derive;
#   5. the ClusterRelease, which is the only source of a NICo node's
#      /etc/spire-agent/agent.conf -- the controller writes none on that path.
#
# The node ID matches by construction rather than by configuration: nico-sim
# reports AttachedDpuMachineID as host-<sha256(node IP)[:8]> and the mock signs
# a subject whose resource ID is host-<sha256(caller IP)[:8]>. The mock's
# Service is therefore pinned to one node and published with
# externalTrafficPolicy: Local, which is what keeps the caller IP intact.

# The images this builds from the fixture the Tilt provider also drives.
# Both carry stub plugins; the tags keep the shipped names so the release
# fixture and the chart values do not have to know the difference.
DSX_IMDS_SERVER_IMAGE="${DSX_IMDS_SERVER_IMAGE:-dsx-imds-node-attestor-server:nvkectl-e2e}"
DSX_IMDS_MOCK_IMAGE="${DSX_IMDS_MOCK_IMAGE:-dsx-imds-attestation-mock:nvkectl-e2e}"
# The mock's defaults, which decide the tenant in the SPIRE agent ID.
DSX_IMDS_TENANT="${DSX_IMDS_TENANT:-operator-1}"
DSX_IMDS_ISSUER="${DSX_IMDS_ISSUER:-https://ds9.dsx.nvid.id}"
DSX_IMDS_NODE_PORT="${DSX_IMDS_NODE_PORT:-30445}"
DSX_IMDS_JWKS_URL="http://dsx-imds-attestation-mock.spire-server.svc.cluster.local:8080/.well-known/jwks.json"

# dsx_imds_require_fixture fails unless the in-repo attestation fixture is
# present. Both plugins build from this repository, so a run needs no second
# checkout.
dsx_imds_require_fixture() {
  [ -d "${DSX_IMDS_FIXTURE_DIR}" ] ||
    fail "the dsx-imds attestation fixture is missing: ${DSX_IMDS_FIXTURE_DIR}"
  [ -d "${DSX_IMDS_FIXTURE_DIR}/stub-agent" ] && [ -d "${DSX_IMDS_FIXTURE_DIR}/stub-server" ] ||
    fail "the dsx-imds attestation fixture has no stub plugins: ${DSX_IMDS_FIXTURE_DIR}"
  log "dsx_imds attestation: stub plugins from ${DSX_IMDS_FIXTURE_DIR}"
}

# dsx_imds_build_agent_plugin builds the agent plugin the node image bakes in.
# It prints nothing; the path is DSX_IMDS_AGENT_PLUGIN.
dsx_imds_build_agent_plugin() {
  DSX_IMDS_AGENT_PLUGIN="${CLI_DIR}/.local/dsx-imds/dsx-imds-node-attestor-agent"
  mkdir -p "$(dirname "${DSX_IMDS_AGENT_PLUGIN}")"
  log "building the dsx_imds stub agent plugin"
  (
    cd "${REPO_ROOT}/controller" &&
      CGO_ENABLED=0 GOOS=linux "${GO}" build -o "${DSX_IMDS_AGENT_PLUGIN}" ./hack/dsx-imds-attestation/stub-agent
  ) || fail "could not build the dsx_imds stub agent plugin"
  [ -x "${DSX_IMDS_AGENT_PLUGIN}" ] || fail "the dsx_imds agent plugin is not executable"
}

# dsx_imds_build_images builds the server plugin and mock images into
# containerd, where the site's nodes import them from.
dsx_imds_build_images() {
  local mirror_args=()
  log "building the dsx_imds stub server plugin image ${DSX_IMDS_SERVER_IMAGE}"
  mapfile -t mirror_args < <(dockerhub_build_args "${DSX_IMDS_FIXTURE_DIR}/Dockerfile.server")
  nerdctl build --file "${DSX_IMDS_FIXTURE_DIR}/Dockerfile.server" \
    --tag "${DSX_IMDS_SERVER_IMAGE}" "${mirror_args[@]}" "${REPO_ROOT}" >/dev/null ||
    fail "could not build ${DSX_IMDS_SERVER_IMAGE}"

  log "building the dsx_imds mock image ${DSX_IMDS_MOCK_IMAGE}"
  mapfile -t mirror_args < <(dockerhub_build_args "${DSX_IMDS_FIXTURE_DIR}/Dockerfile.mock")
  nerdctl build --file "${DSX_IMDS_FIXTURE_DIR}/Dockerfile.mock" \
    --tag "${DSX_IMDS_MOCK_IMAGE}" "${mirror_args[@]}" "${REPO_ROOT}" >/dev/null ||
    fail "could not build ${DSX_IMDS_MOCK_IMAGE}"
}

# dsx_imds_build_node_image builds the worker node image with the agent plugin
# installed, under its own tag. The bootstrap nodes attest over TPM from the
# shared base image, and the Dockerfile's vTPM plumbing differs by method, so
# this must not reuse that tag.
dsx_imds_build_node_image() {
  log "building the dsx_imds worker node image ${DSX_IMDS_NODE_IMAGE}"
  DSX_IMDS_AGENT_PLUGIN_PATH="${DSX_IMDS_AGENT_PLUGIN}" \
    CAPD_SPIRE_ATTESTATION_METHOD=dsxImds \
    make -C "${CLI_DIR}" --no-print-directory ensure-capd-image \
    CAPD_KINDEST_NODE_IMAGE="${DSX_IMDS_NODE_IMAGE}" ||
    fail "could not build the dsx_imds worker node image ${DSX_IMDS_NODE_IMAGE}"
}

# dsx_imds_resolve_node picks the node that publishes the metadata endpoint and
# reads the address the workers reach it on. Sets DSX_IMDS_NODE_HOSTNAME, which
# pins the mock, and DSX_IMDS_ENDPOINT. The workers share the node network, so
# a node's InternalIP is routable from them.
#
# The pin and the address have to name the same node: the mock derives a host
# identity from the caller's address, and only the node publishing the port
# preserves it.
dsx_imds_resolve_node() {
  local kubeconfig="$1" node
  node="$(kubectl --kubeconfig "${kubeconfig}" get nodes \
    -l node-role.kubernetes.io/control-plane \
    -o jsonpath='{.items[0].metadata.name}')" ||
    fail "could not read the site's control-plane nodes for the dsx_imds mock"
  [ -n "${node}" ] || fail "the site has no control-plane node to pin the dsx_imds mock to"
  # The selector is the label, which the node name need not equal.
  DSX_IMDS_NODE_HOSTNAME="$(kubectl --kubeconfig "${kubeconfig}" get node "${node}" \
    -o jsonpath='{.metadata.labels.kubernetes\.io/hostname}')" ||
    fail "could not read ${node}'s kubernetes.io/hostname label"
  [ -n "${DSX_IMDS_NODE_HOSTNAME}" ] || fail "${node} carries no kubernetes.io/hostname label"
  local ip
  ip="$(kubectl --kubeconfig "${kubeconfig}" get node "${node}" \
    -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')" ||
    fail "could not read ${node}'s InternalIP"
  [ -n "${ip}" ] || fail "${node} has no InternalIP"
  DSX_IMDS_ENDPOINT="http://${ip}:${DSX_IMDS_NODE_PORT}"
  log "dsx_imds metadata endpoint ${DSX_IMDS_ENDPOINT} on ${node} (hostname ${DSX_IMDS_NODE_HOSTNAME})"
}

# dsx_imds_write_values writes the two chart value files the stack install
# takes, and prints the --values-for arguments for them.
dsx_imds_write_values() {
  local dir="${SIM_STATE_DIR}/dsx-imds"
  mkdir -p "${dir}"

  # The chart strips "image" and rewrites plugin_cmd to /plugins/<type>/<name>,
  # which is where its init container stages the binary from this image.
  cat >"${dir}/spire-values.yaml" <<EOF
spire-server:
  customPlugins:
    nodeAttestor:
      dsx_imds:
        image:
          registry: ""
          repository: ${DSX_IMDS_SERVER_IMAGE%%:*}
          tag: ${DSX_IMDS_SERVER_IMAGE##*:}
          pullPolicy: IfNotPresent
        plugin_cmd: /opt/spire/plugins/dsx-imds-node-attestor-server
        plugin_checksum: ""
        plugin_data:
          jwks_url: ${DSX_IMDS_JWKS_URL}
          issuer: ${DSX_IMDS_ISSUER}
          audience: spiffe://${SPIRE_TRUST_DOMAIN}/spire/server
EOF

  # pluginChecksum stays empty on purpose: the controller then renders the
  # literal \${DSX_IMDS_PLUGIN_CHECKSUM}, which the SPIRE agent expands from the
  # node image's own spire-agent.env, so the checksum follows the image.
  cat >"${dir}/controller-values.yaml" <<EOF
nodeAgent:
  spireAttestationMethod: dsxImds
  dsxImds:
    operatorTenant: ${DSX_IMDS_TENANT}
    endpoint: ${DSX_IMDS_ENDPOINT}
    pluginChecksum: ""
EOF
  printf '%s\n' "--values-for" "spire=${dir}/spire-values.yaml" \
    "--values-for" "controller=${dir}/controller-values.yaml"
}

# dsx_imds_deploy_mock applies the metadata fixture and waits for it. The SPIRE
# server plugin resolves the JWKS lazily, so this can follow the stack install.
dsx_imds_deploy_mock() {
  local kubeconfig="$1"
  log "deploying the dsx_imds metadata mock on ${DSX_IMDS_NODE_HOSTNAME}"
  sed -e "s|__IMAGE__|${DSX_IMDS_MOCK_IMAGE}|" -e "s|__MANAGEMENT_NODE__|${DSX_IMDS_NODE_HOSTNAME}|" \
    "${DSX_IMDS_FIXTURE_DIR}/deploy.yaml" |
    kubectl --kubeconfig "${kubeconfig}" apply -f - ||
    fail "could not deploy the dsx_imds metadata mock"
  if ! kubectl --kubeconfig "${kubeconfig}" -n spire-server rollout status \
    deployment/dsx-imds-attestation-mock --timeout=5m; then
    # A rollout that never creates a pod times out saying only that. The
    # ReplicaSet carries the reason -- an image the node never imported, a
    # nodeSelector matching nothing, or a Pod Security Standard the fixture
    # violates, which is admission refusing it rather than anything failing.
    fail "the dsx_imds metadata mock did not become ready" \
      "$(kubectl --kubeconfig "${kubeconfig}" -n spire-server describe replicaset \
        -l app.kubernetes.io/name=dsx-imds-attestation-mock 2>&1 | tail -n 25)" \
      "$(kubectl --kubeconfig "${kubeconfig}" -n spire-server get pods \
        -l app.kubernetes.io/name=dsx-imds-attestation-mock -o wide 2>&1)"
  fi
  log "PASS: the dsx_imds metadata mock serves ${DSX_IMDS_ENDPOINT}"
}

# dsx_imds_release_with_attestor prints the ClusterRelease fixture with its
# SPIRE node attestor swapped for dsx_imds.
#
# This is the piece the controller settings alone cannot reach. On the NICo
# path the node's /etc/spire-agent/agent.conf comes only from the release's
# machineInit.userDataTemplate -- unlike the CAPI path, the controller
# contributes no SPIRE config to it -- so a release that hardcodes the TPM
# attestor keeps TPM however the controller is deployed.
#
# The block is replaced in the raw text rather than through a YAML round trip,
# so every other byte of the fixture reaches the cluster unchanged. The
# audience stays a template expression, which the controller renders with the
# trust domain it is already substituting.
dsx_imds_release_with_attestor() {
  local fixture="$1"
  grep -q 'NodeAttestor "tpm" {' "${fixture}" ||
    fail "${fixture} has no TPM NodeAttestor to replace; the release fixture changed shape"
  awk -v endpoint="${DSX_IMDS_ENDPOINT}" '
    skip {
      if ($0 == indent "}") { skip = 0 }
      next
    }
    match($0, /^[[:space:]]*NodeAttestor "tpm" \{/) {
      indent = $0
      sub(/NodeAttestor.*/, "", indent)
      printf "%sNodeAttestor \"dsx_imds\" {\n", indent
      printf "%s    plugin_cmd = \"/usr/local/lib/spire-agent/dsx-imds-node-attestor-agent\"\n", indent
      printf "%s    plugin_checksum = \"${DSX_IMDS_PLUGIN_CHECKSUM}\"\n", indent
      printf "%s    plugin_data {\n", indent
      printf "%s        endpoint = \"%s\"\n", indent, endpoint
      printf "%s        audience = \"spiffe://{{ .TrustDomain }}/spire/server\"\n", indent
      printf "%s    }\n", indent
      printf "%s}\n", indent
      skip = 1
      next
    }
    { print }
  ' "${fixture}"
}

# dsx_imds_assert_attested fails unless a worker reached the site's SPIRE
# through the dsx_imds attestor.
#
# Without this the lane cannot tell the method apart: a worker that fell back
# to TPM, or a release whose attestor was never swapped, still joins the
# cluster and still passes TestE2E_SelfAdopt. Only the agent's SPIRE ID says
# which plugin attested it, and the tenant segment proves the identity came
# from the metadata endpoint rather than from a TPM.
dsx_imds_assert_attested() {
  local kubeconfig="$1" want agents
  want="/spire/agent/dsx_imds/tenant/${DSX_IMDS_TENANT}/bm/"
  agents="$(kubectl --kubeconfig "${kubeconfig}" -n spire-server exec spire-server-0 \
    -c spire-server -- /opt/spire/bin/spire-server agent list 2>/dev/null)" ||
    fail "could not list the site's SPIRE agents"
  printf '%s\n' "${agents}" | grep -q "${want}" ||
    fail "no worker attested through dsx_imds" \
      "expected a SPIRE agent under ${want}, and the site has:" "${agents}"
  log "PASS: a worker attested through dsx_imds under ${want}"
  printf '%s\n' "${agents}" | grep "${want}" | sed 's/^/[nvkectl-bootstrap-e2e]   /'
}
