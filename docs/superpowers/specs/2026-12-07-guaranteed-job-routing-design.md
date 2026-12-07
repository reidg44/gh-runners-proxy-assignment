# Guaranteed Job Routing — Design Spec

- **Status:** Implemented (2026-12-07) — see §11 for where the code differs from this design
- **Date:** 2026-12-07
- **Scope:** `internal/scaler`, `internal/runner`, `internal/state`, `internal/proxy` (new gate listener), `config.yaml`, e2e workflows

## 1. Summary

**Question:** When several jobs start around the same time and the listener spins up a runner for each, can we guarantee that each job runs on the runner sized for it?

**Answer: No, not with the current design.** The current design is best effort. Under queue pressure it pairs jobs with the wrong runners, and we have measured that it does: 10 of 60 jobs (17%) ran with the wrong CPU/memory limits in run `29021051483` (`max_runners=6`, 60 jobs, 6 high-cpu).

The cause is structural, not a bug in our code. GitHub decides which job goes to which runner, and nothing in the scale-set API lets us tie a runner to a job.

**Recommendation:** Add a **job-start gate**. A runner hook stops each job before its first step. While the job waits, the listener learns which job GitHub actually gave that runner and resizes the container to match (`docker update`). Only then does the job continue. This turns "the right runner" into a guarantee about limits: **no workflow step ever runs under limits other than the ones its job class calls for.** It uses only documented features: the GitHub runner hook and the Docker update API. Workflows keep the single `gh-proxy-runner` label.

## 2. How routing works today

```mermaid
sequenceDiagram
    participant GH as GitHub (broker)
    participant L as Listener (scaler)
    participant D as Docker
    participant R as Runner container

    GH->>L: JobAssigned {JobID, JobDisplayName, RunnerRequestID}
    L->>L: classify(JobDisplayName) → profile
    L->>GH: GenerateJitRunnerConfig {Name: runner-<profile>-<jobID>}
    L->>D: ContainerCreate (NanoCPUs, Memory from profile)
    D->>R: start run.sh
    R->>GH: register + poll for a job
    GH-->>R: next queued job (any job for this scale set)
    GH->>L: JobStarted {RunnerName, JobDisplayName}
    R->>R: run steps
    GH->>L: JobCompleted
    L->>D: collect metrics, stop, remove
```

The listener sizes the container for the job named in `JobAssigned`. But the runner then asks GitHub for "a job", not "this job". GitHub sends whichever queued job it chooses.

## 3. Why there is no guarantee today

### 3.1 A JIT runner can't be tied to a job

`scaleset` v0.5.0 `types.go:93`:

```go
type RunnerScaleSetJitRunnerSetting struct {
    Name       string `json:"name"`
    WorkFolder string `json:"workFolder"`
}
```

Those are the only fields. The job ID in our runner name (`runner-high-cpu-<jobID>`) is a label for humans. GitHub never reads it as a binding.

### 3.2 Job acquisition happens per scale set, not per runner

`JobAvailable.AcquireJobURL` acquires a job for the **scale set**. After that, any idle runner registered to the scale set can receive it. Every runner carries the same label (`gh-proxy-runner`), so GitHub treats them as interchangeable.

### 3.3 GitHub gives the next queued job to the first runner that is ready

When two runners are being created at once, container start-up time decides which one asks first. In practice:

1. Job **H** (high-cpu) and job **L** (low-cpu) are queued at nearly the same time.
2. The listener starts `runner-high-cpu-H` (4 CPU / 8g) and `runner-low-cpu-L` (1 CPU / 2g).
3. `runner-low-cpu-L` registers first and gets the job at the head of the queue, which is **H**.
4. `runner-high-cpu-H` gets **L**.
5. Result: a symmetric swap. H runs on 1 CPU, and L runs on 4 CPUs.

This is exactly the pattern seen in run `29021051483`: 5 high-cpu jobs on low-cpu runners and 5 low-cpu jobs on the high-cpu runners that were meant for them.

### 3.4 Earlier "perfect" runs were luck

Runs `28975485946` (30 jobs) and `28976098632` (60 jobs) at `max_runners=10` routed every job correctly. Job waves happened to line up with runner start order. When `max_runners` dropped to 6, the queue got deeper and the swaps appeared.

### 3.5 Reconcile fixes the count, not the pairing

`reconcileRunnerCount` (`internal/scaler/scaler.go`) compares `Statistics.TotalAssignedJobs` with the active runner count and starts more runners if there are too few. It never changes which job lands on which runner, and it can't.

### 3.6 Side effect: adaptive metrics are recorded under the wrong job

`handleJobStarted` marks the runner busy but never updates `RunnerInfo.JobName` or `Profile` to the job that actually started. `collectAndRecord` then saves usage under the job the runner was **provisioned for**. Every swap therefore corrupts the history for two job names. For example, H's 4-CPU workload is recorded as L's usage. The adaptive adjuster then oversizes L next time and undersizes H. This bug exists today, whatever routing fix we choose.

## 4. What "guarantee" means here

Runners are interchangeable containers. What matters is the limits a job runs under, not the runner's name. So the invariants are:

- **Safety (I1):** No workflow step of job *J* runs in a container whose cgroup CPU or memory limit differs from `effectiveProfile(J)`. `effectiveProfile` is the classified profile after any adaptive adjustment.
- **Liveness (I2):** Every job either runs under the correct limits or **fails loudly** with a clear reason. A job never runs silently under the wrong limits, and it never hangs forever.
- **Attribution (I3):** Metrics are recorded under the job that actually ran on the container.

Any option that can't promise I1 is not a guarantee, however rarely it fails.

## 5. Options

| # | Option | Guarantees I1? | Single label kept? | Depends on undocumented behavior? | Status |
|---|--------|----------------|--------------------|-----------------------------------|--------|
| A | Job-start gate + resize | **Yes** | Yes | No | **Recommended** |
| B | One scale set per profile | **Yes** (GitHub label matching) | No | No | Rejected earlier (workflows must change `runs-on`) |
| C | Proxy refuses the wrong job at acquire time (MITM) | No | Yes | Yes | Research only; code lost |
| D | Hook fails mismatched jobs, then rerun | Yes, but jobs fail | Yes | No | Rejected |
| E | Keep only one idle runner at a time | No | Yes | No | Rejected |

### Option A — Job-start gate + resize (recommended)

Detailed in §6. In short: a pre-job hook blocks before the first step. The listener uses `JobStarted` to learn which job the runner really got, resizes the container if needed, and then releases the hook.

**Why it guarantees I1:** GitHub documents that a pre-job script runs "before the job starts running", and that a nonzero exit means the job "will not run and will be marked as failed". Every step therefore runs after the resize, or not at all.

**Relation to the earlier rejection of "after-the-fact resize":** the idea rejected earlier resized a container while the job was already running, so early steps ran under the wrong limits. The gate resizes **before** any step runs, which closes that window.

### Option B — One scale set per profile

Create one scale set per profile, each with its own label (for example `gh-proxy-runner-high-cpu`). GitHub's label matching then guarantees placement.

- **Cost:** each workflow must pick the label (`runs-on: gh-proxy-${{ matrix.profile }}`). Classification moves out of `config.yaml` and into every workflow, so the glob matching on job names no longer does anything. One message session per scale set.
- **Status:** rejected earlier because it changes workflows. It is listed here because it is the only other option with a hard guarantee.

### Option C — Proxy refuses the wrong job at acquire time (MITM)

What the probe showed (2026-07-09, run `29044958217`) about the runner's protocol after TLS interception:

1. `POST /session` — the body has `agent.name` (the runner identity).
2. `GET /message` (long poll) — the broker offers a job request.
3. `POST /{poolId}/acquirejob` with `{jobMessageId, runnerOS, billingOwnerId}` — returns 200 and the job.
4. `renewjob` / `completejob` / `DELETE /session`.

Idea: when a runner tries to acquire a job of the wrong class, the proxy returns a fake 409 so that a correctly sized runner takes it.

Why this is **not** a guarantee:

- **What happens after the refusal is GitHub's choice.** We never saw a 409 at low scale. We don't know whether the job goes back to the queue and on to another runner, or keeps coming back to the same one (a livelock).
- **Correlation is unproven.** We would need to show that `jobMessageId` matches the listener's `JobAssigned.RunnerRequestID`. Without that match, the proxy doesn't know the job's class at acquire time.
- **It depends on an undocumented, internal protocol** that GitHub can change at any time.
- **It needs our own CA built into the runner image** (`Dockerfile.runner-mitm`). It also needs an exclusion for `results-receiver.actions.githubusercontent.com`, which pins its certificate. When the exclusion was missing, log upload broke.
- **The probe code no longer exists.** `internal/mitm`, `Dockerfile.runner-mitm`, `docs/mitm-probe.md`, and the proxy inspect and identity changes were never committed. Nothing of them is in git history. Using this option means rebuilding all of it.

C stays useful as research into how GitHub behaves, but it can't be the guarantee.

### Option D — Hook fails mismatched jobs, then rerun

The same hook as in A, but on a mismatch it exits nonzero, and a bot reruns the failed jobs. It meets I1 but breaks I2's intent: real failures pile up in run history, reruns cost minutes, and `fail-fast` matrices cancel sibling jobs. Rejected. A already gives the same safety without failing anything.

### Option E — Keep only one idle runner at a time

If only one unassigned runner is ever registered, any queued job could still go to it. That doesn't tie a runner to a job, and it limits job start-up to one at a time. Rejected.

## 6. Detailed design: Option A

### 6.1 Overview

```mermaid
sequenceDiagram
    participant GH as GitHub
    participant L as Listener (scaler + gate)
    participant D as Docker
    participant R as Runner
    participant Hk as job-started hook

    GH->>L: JobAssigned (job H)
    L->>D: create runner-high-cpu-H (4 CPU / 8g) + copy hook + start
    GH-->>R: runner-low-cpu-L receives job H
    R->>Hk: run ACTIONS_RUNNER_HOOK_JOB_STARTED (before step 1)
    Hk->>L: POST /v1/gate {runner, token}
    Note over L: wait for JobStarted(runner-low-cpu-L)
    GH->>L: JobStarted {RunnerName: runner-low-cpu-L, JobDisplayName: H}
    L->>L: classify(H) → high-cpu; effectiveProfile(H) = 4 CPU / 8g
    L->>D: ContainerUpdate(runner-low-cpu-L, NanoCPUs=4e9, Memory=8g, MemorySwap=8g)
    L->>L: rebind state: runner-low-cpu-L → job H, profile high-cpu
    L-->>Hk: 200 {resized: true, cpus: 4, memory: 8g}
    Hk-->>R: exit 0
    R->>R: steps run under 4 CPU / 8g
```

### 6.2 Components

**1. Hook script** — a new file, `internal/runner/hooks/job-started.sh`, built into the binary with `//go:embed`.

- Copied into each container at `/opt/gh-proxy/job-started.sh` (mode `0755`) with `ContainerCopyToContainer` between `ContainerCreate` and `ContainerStart`. The copy runs as root, so it can write to `/opt`, which is root-owned. GitHub's docs say hooks must not live in the runner application directory, and in this image that directory is `/home/runner`.
- Verified in `ghcr.io/actions/actions-runner:latest` (image `sha256:6d0b2d80…`): `curl` and `jq` are present, and `/opt` is owned by root.
- Logic, roughly:

  ```bash
  #!/usr/bin/env bash
  set -euo pipefail
  # Every value comes from env vars the provisioner sets. RUNNER_NAME is not
  # documented as available to hooks, so we pass our own.
  resp=$(curl --noproxy '*' -sS --fail-with-body \
      --max-time "${GH_PROXY_GATE_TIMEOUT:-180}" \
      -H "Authorization: Bearer ${GH_PROXY_GATE_TOKEN}" \
      -d "{\"runner\":\"${GH_PROXY_RUNNER_NAME}\"}" \
      "${GH_PROXY_GATE_URL}/v1/gate") || {
    echo "::error::gh-proxy gate failed: ${resp:-no response}"
    exit 1
  }
  echo "gh-proxy gate: ${resp}"
  ```

- GitHub's docs say "there is currently no timeout setting" for hooks, so the script enforces one with `--max-time`.
- Output appears under the **Set up runner** step, which gives a visible record of every resize.

**2. Provisioner changes** (`internal/runner/runner.go`, `StartRunner`):

- New env vars: `ACTIONS_RUNNER_HOOK_JOB_STARTED=/opt/gh-proxy/job-started.sh`, `GH_PROXY_RUNNER_NAME`, `GH_PROXY_GATE_TOKEN` (32 random bytes per runner), `GH_PROXY_GATE_URL` (`http://<GatewayIP()>:<gate port>`), and `GH_PROXY_GATE_TIMEOUT`.
- Set `MemorySwap` equal to `Memory` when the container is created. Docker refuses `docker update --memory` above the current memory-swap limit unless memory-swap is updated at the same time. Setting them equal also turns off swap inside runners, which keeps the limits honest.
- New method: `UpdateResources(ctx, containerID, nanoCPUs, memoryBytes int64) error`, which calls `ContainerUpdate` with `Resources{NanoCPUs, Memory, MemorySwap: memoryBytes}`. Add it to the `RunnerProvisioner` interface so the scaler can call it, and to the test fake.

**3. Gate server** (new package `internal/gate`):

- It listens on its own address, `gate.listen_addr`, default `:8081`. It is **not** part of the CONNECT proxy, for two reasons. Runner containers have `http_proxy` set, so a plain request to the proxy port would loop through `handleHTTP`. And keeping the gate separate keeps the proxy free of control-plane logic. The hook calls it with `--noproxy '*'`.
- `POST /v1/gate` `{runner}` with `Authorization: Bearer <token>`:
  1. Look up the runner in `state.Store`. If it is unknown, or the token doesn't match (constant-time compare), return `403`.
  2. Wait on that runner's **binding channel** until `JobStarted` for this runner has been processed, or until `gate.wait_timeout` passes.
  3. Return the result of the resize (§6.3): `200 {resized, job, profile, cpus, memory}`, or `409`/`503` with a reason. Any status other than 200 makes the hook exit 1, so the job fails loudly (I2).
- Calls are idempotent. A repeat call for an already-bound runner returns the stored result right away.
- The token stops a job's steps from triggering a resize of some *other* runner. A job can call the gate for its own runner, but that does nothing: the result depends only on what GitHub reported in `JobStarted`.
- Identity comes from the request body and token, not the source IP. This avoids the Docker Desktop problem where every connection arrives from `127.0.0.1` (see `AGENTS.md`).

**4. Scaler changes** (`internal/scaler/scaler.go`):

- `handleJobStarted` becomes the **binding point**:
  1. `profile := classify(job.JobDisplayName)`, then `eff := effectiveProfile(profile, job.JobDisplayName)`, using the same adaptive logic as `provisionRunner`. Move that logic into a shared helper.
  2. If `eff` differs from the runner's current allocation, call `UpdateResources`. A no-op when they already match, which should be the common case.
  3. `store.Bind(runnerName, jobID, jobDisplayName, profileName, eff.CPUs, eff.Memory)` updates `JobID`, `JobName`, `Profile`, and `Allocated*`. This also fixes attribution (§3.6, I3).
  4. Send the outcome to the runner's binding channel to release any waiting gate request.
  5. Log `runner bound` with `provisioned_for`, `actual_job`, `resized`, and before/after limits. Add a `misroute` field that is true when the job class differs from the class the runner was provisioned for.
- `handleJobStarted` now calls Docker, so it must not block the message loop: run the resize in a goroutine tracked by `s.completions`, the same pattern as completion cleanup.
- `pendingJobs` bookkeeping stays the same. Reconcile still fixes the runner count. With the gate, reconcile runners (`JobName == ""`) get their real job identity when they bind, so their metrics are recorded too.

**5. State store** (`internal/state/state.go`):

- `RunnerInfo` gains `GateToken string`, `ProvisionedFor string` (the original job ID, kept for logs), and a binding result plus a `chan struct{}` that is closed on bind.
- New `Bind(...)` and `WaitBound(ctx, name) (BindResult, error)`.

### 6.3 Resize rules

| Case | Action | Risk | Handling |
|------|--------|------|----------|
| Same profile and same adjusted limits | none | — | return `resized:false` |
| Grow CPU | `NanoCPUs` up | host has fewer CPUs than requested | Docker returns an error → gate `503`, job fails loudly. Profile `max_cpus` must be ≤ host CPUs (validate at startup). |
| Shrink CPU | `NanoCPUs` down | none | always safe |
| Grow memory | `Memory` and `MemorySwap` up together | host / Docker VM overcommit | the capacity check (§6.4) runs before the update |
| Shrink memory | `Memory` and `MemorySwap` down | current usage above the new limit → kernel reclaim fails, update errors | at hook time only `Runner.Listener`/`Runner.Worker` are running (a few hundred MB). The 2g floor of `low-cpu` is far above that. On error → gate `503`. |

The cgroup files inside the container (`cpu.max`, `memory.max`) change immediately on `ContainerUpdate`, so the `read-limits` composite action in the e2e workflows sees the corrected values.

### 6.4 Capacity accounting

Swaps observed so far are symmetric: one high-cpu runner and one low-cpu runner trade jobs, so the total allocation doesn't change. That is not guaranteed. With three high-cpu jobs and only one high-cpu runner left, a burst could bind three low-cpu runners to high-cpu jobs at once.

- Track `AllocatedTotal{CPU, Memory}` in `state.Store`, updated on add, bind, and remove.
- New config `runner.host_capacity: {cpus, memory}`. Default: host CPUs, and the Docker VM's memory reported by `docker info`.
- Before a resize that grows allocation: if the new total would exceed capacity, **wait** (bounded by `gate.wait_timeout`) for completions to free capacity, then retry. If it is still over capacity at the timeout, return `503` and the job fails loudly.
- This also adds the admission control that `test-stress-baseline` found missing: today the system degrades silently past about 6 runners.

### 6.5 Configuration

```yaml
gate:
  enabled: true            # false = today's best-effort behavior
  listen_addr: ":8081"
  wait_timeout: 180s       # longest a job waits for JobStarted + capacity
runner:
  host_capacity:           # optional; defaults to what Docker reports
    cpus: "8"
    memory: "7.5g"
```

`config.Validate` checks that every profile's `max_cpus` and `max_memory` fit inside `host_capacity`. When `gate.enabled` is false, the hook env var is not set and nothing changes.

### 6.6 Failure modes

| Failure | Effect | Invariant |
|---------|--------|-----------|
| `JobStarted` arrives late (long-poll lag) | gate waits; job start delayed by seconds | I1 holds |
| `JobStarted` never arrives (listener restarted mid-job, message lost) | gate times out → hook exits 1 → job fails with `gh-proxy gate failed: timeout waiting for JobStarted` | I1 holds, I2 fails loudly |
| Listener down entirely | curl connection refused → job fails right away | I1 holds, I2 fails loudly |
| `ContainerUpdate` error | gate `503` with the Docker error → job fails | I1 holds, I2 fails loudly |
| Host out of capacity | gate waits, then `503` | I1 holds, I2 fails loudly |
| Job cancelled while waiting at the gate | runner stops the hook; `JobCompleted` cleans up as today | — |
| Listener restart with runners still registered | new process has no tokens or state → `403` → those jobs fail | stopping all containers at shutdown (`StopAll`, already done) makes this rare |

Recovery after a listener restart (rebuilding state from Docker labels) is **out of scope**. Failing loudly is acceptable for v1.

### 6.7 Observability

- Listener logs: `runner bound` (each bind), `runner resized` (before → after), `gate wait` (duration), `gate failed` (reason).
- Hook output under **Set up runner** in each job's log.
- `scripts/e2e.sh` adds counts of `misroute=true` and `resized=true` to its summary.

## 7. Testing plan

### Unit tests

- `internal/scaler`:
  - `JobStarted` for a runner provisioned for a different class → `UpdateResources` is called with the job's effective profile; the store is rebound; the gate waiter is released.
  - Same class → no update.
  - Metrics are recorded under the bound job's name and profile, not the provisioned one. Regression test for §3.6.
  - A reconcile runner (`JobName == ""`) binds and records metrics.
- `internal/gate`:
  - Token mismatch → 403. Unknown runner → 403.
  - Waits until bind, then 200.
  - Timeout → 503.
  - A repeat call after bind returns at once.
- `internal/state`: `Bind`, `WaitBound` with cancellation, capacity totals.
- `internal/runner`: `UpdateResources` sets `MemorySwap` equal to `Memory` (fake Docker client). The hook file is copied with mode `0755`.
- `internal/config`: profile ceilings above `host_capacity` are rejected.

### End-to-end tests

- **`test-stress`** at `max_runners=6`, 60 jobs, 6 high-cpu: the same setup that gave 17% misroutes.
  - Pass criteria: **zero limit mismatches.** Misroutes by name may still happen and are now reported, not failed.
  - Change the `gate` job's misroute check (job class vs `runner.name` class) from a failure to a report, because runner names no longer say anything about limits. Keep limit mismatches as a hard failure.
  - Run it three times: the bug depends on timing, so one pass proves little.
- **`test-case-10`** and **`test-adaptive-scaling`**: must still pass. With adaptive scaling on, check that phase-2 limits come from the bound job's history.
- **Gate failure path:** stop the listener while a job waits at the gate. The job must fail with the gate error, and no step may run.
- These need Reid's `GH_TOKEN` (the agent token gets 403), and workflow edits must be pushed before dispatch.

## 8. Rollout

1. Fix metrics attribution (§3.6) on its own first. It is small, it is wrong today, and it has a clear regression test.
2. Add `MemorySwap = Memory` at creation (on its own; no change in behavior).
3. Gate, hook, and resize behind `gate.enabled` (default `false`).
4. Change the `test-stress` assertions; run e2e with the gate on (3× stress).
5. Turn on by default; update README, AGENTS.md, and the architecture notes.

## 9. Open questions

1. **Does `JobStarted` always arrive at the listener before or soon after the hook starts?** Expected, but not verified: we haven't confirmed whether GitHub emits `JobStarted` before or after the runner runs its hooks. The gate is correct either way, because it waits; only latency is at stake. Measure the real gate wait times in e2e. If waits are often long, consider triggering the bind from the broker message in Option C's research.
2. **Is `RUNNER_NAME` available in the hook's environment?** GitHub's docs only say hooks get "the default variables". This design doesn't depend on it, because we pass `GH_PROXY_RUNNER_NAME`.
3. **Should we stop classifying at provision time?** With the gate, every runner could start at the default profile and grow at bind. That is simpler, but every high-cpu job would then need a resize, and capacity accounting would see each grow later. Keeping classification at provision time makes most binds no-ops. Recommendation: keep it.
4. **Kubernetes portability.** `docker update` maps to in-place pod resize (`resize` subresource, beta since Kubernetes 1.33). Check this before any Kubernetes port.

## 10. References

- `scaleset` v0.5.0: `types.go` (`RunnerScaleSetJitRunnerSetting`, `JobMessageBase.RunnerRequestID`, `JobStarted.RunnerName`)
- GitHub Docs, "Running scripts before or after a job": `ACTIONS_RUNNER_HOOK_JOB_STARTED`, absolute path, no built-in timeout, nonzero exit fails the job, output under **Set up runner**. <https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/run-scripts>
- Runs: `28975485946`, `28976098632` (correct routing at `max_runners=10`), `29021051483` (17% misroute at `max_runners=6`), `29044958217` (MITM probe against real GitHub)
- `docs/superpowers/specs/2026-04-06-adaptive-resource-scaling-design.md`

## 11. Implementation notes (deviations from the design)

- **`runner.host_capacity` is opt-in, with no default from `docker info`.** §6.4 proposed defaulting capacity to Docker's CPUs and memory and validating every profile against it. With the shipped config that fails at startup (`high-cpu` is `8g` and `max_memory: 16g` on a 7.75GiB VM), and even if it loaded, the sum of limits (5×2g + 8g = 18g at `max_runners: 6`) is already over a 7.75g cap, so every growing bind would wait and then fail. Profile limits here are ceilings, not reservations. So the cap applies only when `host_capacity` is set. What is always checked at startup is the hard Docker limit: a profile's `cpus`/`max_cpus` above the CPUs `docker info` reports is an error (Docker rejects it: "range of CPUs is from 0.01 to 12.00").
- **Every gate failure is `503`** with the reason in the body (`timeout waiting for JobStarted`, `timeout waiting for host capacity`, `resizing container: …`, `listener shutting down`, `runner removed before its job was bound`). Bad token or unknown runner is `403`; a bad body is `400`.
- **The hook's curl timeout is `wait_timeout + 15s`**, so the gate's own `503` reaches the job log instead of a bare curl timeout.
- **Identity is rebound even with the gate off** (`gate.enabled: false`): `JobStarted` updates `JobID`/`JobName`/`Profile`, so §3.6 attribution is fixed in both modes. Without the gate, the metrics record keeps the limits the container really had.
- **Rebinding is split in two.** The identity rebind (`AssignJob`) is synchronous in the message loop, and the resize plus `Bind` run in a goroutine. Completion cleanup waits for an in-flight bind (`awaitBind`) before collecting metrics, so a record never mixes the old allocation with the new job.
- **Binds use the run context**, so shutdown ends capacity waits at once (the held job fails with `listener shutting down`) instead of holding `Run` open for `wait_timeout`.
- **Open question 1 answered, and it forced a change outside the gate.** In the first 60-job stress run (2026-12-07), jobs waited 35-45s at the gate and only ~3 of 6 slots were in use. `JobStarted` only ever arrived bundled with another job's `JobCompleted`, or after a ~50s long-poll timeout. The cause: the scaler sent `max_runners − active` as `X-ScaleSetMaxCapacity`, which is 0 when every slot is busy, and the broker then holds back all messages. Jobs held at the gate can't complete, so they all waited out the timeout. The scaler now sends the total `max_runners`, as the SDK's own `listener.Run` does.
- **Local `max_runners` cap.** After the capacity change, the broker assigned 8 jobs against a capacity of 6 at startup, and 8 containers ran at once. The header is a hint, not a limit: the SDK's own example scaler also caps locally (`min(maxRunners, minRunners+count)` in `examples/dockerscaleset/scaler.go`). The scaler now defers jobs assigned while every slot is busy and provisions them as slots free up. The Statistics reconcile is capped the same way.
- **Known latency cost: last-slot gate waits.** At saturation, the runner that fills the last slot often waits 12-23s at the gate: the broker holds its `JobStarted` until the next completion (11 of 60 waits over 10s; mean 3.4s, median under 1s). Sending `max_runners + 1` as the header did not help (14 waits over 10s, mean 4.7s, and the broker over-assigned more: 53 deferrals against 21), so it was reverted. Jobs still get correct limits; only their start is delayed.
- **`host_capacity` validation also covers each profile's baseline** `cpus`/`memory`, not only `max_*`.

## 12. Verification results (2026-12-07)

| Test | Run | Result |
|---|---|---|
| `test-case-10` | 47905446785 | Pass. Gate waits: mean 1.3s, max 4.5s |
| `test-stress` 60 jobs / 6 high-cpu, #1 | 47905713051 | Pass. 0 limit mismatches. 2 misroutes resized (1/2g ↔ 4/8g). Peak 8 containers, which led to the local cap |
| `test-stress` #2 (with local cap) | 47908298642 | Pass. 0 mismatches. Peak 6 containers. 21 jobs deferred |
| `test-stress` #3 (`max_runners + 1` header experiment, reverted) | 47911121211 | Pass. 0 mismatches. Peak 6 containers |
| `test-adaptive-scaling` | 47917111517 | Pass. 2 phase-2 runners resized at bind to their adjusted limits |
| Gate failure path | 47917494360 | Pass. Listener frozen, then killed with SIGKILL while the hook's request was open. The job failed in "Set up runner" with `gh-proxy gate failed: curl: (52) Empty reply from server`. Every workflow step was skipped |

The failure path was run by hand: the proxy and the listener ran as separate processes (`cmd/proxy` + `cmd/listener`), so the runner could still reach GitHub after the listener died.
