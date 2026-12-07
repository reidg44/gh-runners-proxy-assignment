#!/usr/bin/env bash
# gh-proxy job-start gate (ACTIONS_RUNNER_HOOK_JOB_STARTED).
#
# The runner runs this hook before the job's first step. It blocks until the
# gh-proxy listener has seen which job GitHub actually gave this runner and
# resized the container to that job's limits. Any failure exits nonzero, and
# GitHub then fails the job without running a single step — so no step ever
# runs under the wrong CPU/memory limits.
#
# Every value comes from env vars the provisioner sets. RUNNER_NAME is not
# documented as available to hooks, so gh-proxy passes its own.
set -euo pipefail

echo "gh-proxy gate: waiting for the listener to bind ${GH_PROXY_RUNNER_NAME} to its job"

# --noproxy: the container's http_proxy points at the CONNECT proxy, but the
# gate is a separate plain-HTTP listener.
if ! resp=$(curl --noproxy '*' -sS --fail-with-body \
    --max-time "${GH_PROXY_GATE_TIMEOUT:-195}" \
    -H "Authorization: Bearer ${GH_PROXY_GATE_TOKEN}" \
    -H "Content-Type: application/json" \
    -d "{\"runner\":\"${GH_PROXY_RUNNER_NAME}\"}" \
    "${GH_PROXY_GATE_URL}/v1/gate" 2>&1); then
  echo "::error::gh-proxy gate failed: ${resp:-no response}"
  exit 1
fi

echo "gh-proxy gate: ${resp}"
