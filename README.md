# gh-runners-proxy-assignment

Intelligent job-to-runner routing for GitHub Actions. Routes matrix workflow jobs to Docker containers with matching hardware profiles (CPU, memory) based on job display names — something GitHub doesn't natively support.

## Problem

GitHub Actions matrix workflows with self-hosted runners randomly assign jobs to any runner with a matching label. There's no way to say "this job needs 4 CPUs" and have GitHub pick the right runner. If you have jobs with different resource requirements sharing the same label, assignment is a coin flip.

## Solution

This project sits between GitHub and the runners. It listens for job events via the [actions/scaleset SDK](https://github.com/actions/scaleset), classifies each job by its display name using glob patterns, and provisions a JIT (just-in-time) Docker container with the right CPU/memory limits. Because GitHub can still hand any queued job to any idle runner, a **job-start gate** holds each job before its first step until the listener has resized the container to the job that actually landed there — so no step runs under another job class's limits. An HTTP CONNECT proxy logs all runner-to-GitHub traffic with runner/profile identification.

### How it works

1. GitHub sends a `JobAssigned` message for each queued job
2. The **classifier** matches the job's display name against glob patterns in `config.yaml` (e.g., `high-cpu*` → 4 CPUs, `low-cpu*` → 1 CPU)
3. The **scaler** generates a JIT runner config and starts a Docker container with the matching resource profile
4. The runner registers with GitHub and receives *a* queued job — not necessarily the one it was provisioned for
5. The runner's **job-start hook** calls the gate and waits. When `JobStarted` names the job the runner really got, the scaler resizes the container to that job's profile (`docker update`) if needed, then releases the hook. The job's steps run under the right limits, or the job fails loudly with the gate's reason
6. The **proxy** intercepts all HTTPS traffic from runners, identifying each by container IP and logging the runner name, profile, and target host
7. On job completion, metrics are recorded under the job that actually ran, and the container is stopped and removed

### Architecture

```
GitHub Actions
     │
     ▼
┌─────────────┐    JobAssigned/Started/Completed messages
│  Scaleset    │◄──────────────────────────────────────────
│  SDK         │
└──────┬──────┘
       │ classify job name → profile
       ▼
┌─────────────┐    JIT config + docker create
│  Runner      │──────────────────────────────►  Docker containers
│  Provisioner │◄── docker update (resize) ──┐   (CPU/mem limits)
└──────────────┘                             │        │      │
                                   ┌─────────┴──┐     │      │ job-start hook:
                                   │ Job-start  │◄────┼──────┘ POST /v1/gate,
                                   │ gate :8081 │     │        waits for JobStarted
                                   └────────────┘     │ HTTPS traffic
                                                      ▼
                                                ┌───────────┐
                                                │  HTTP      │
                                                │  CONNECT   │
                                                │  Proxy     │
                                                └───────────┘
```

## Project Structure

```
cmd/
  all/main.go              Combined entry point (listener + proxy)
  listener/main.go         Listener-only entry point
  proxy/main.go            Proxy-only entry point
internal/
  bootstrap/               Shared wiring: scaleset client/session, provisioner, scaler
  classifier/              Job display name → profile matching (glob)
  config/                  YAML config loading and validation
  dockerutil/              Shared Docker client and ID helpers
  gate/                    Job-start gate HTTP server (POST /v1/gate)
  metrics/                 Adaptive scaling: usage history (SQLite), collector, adjuster
  proxy/                   HTTP CONNECT proxy with runner identification
  runner/                  Docker container lifecycle (create, resize, stop, network)
    hooks/job-started.sh   Embedded job-start hook copied into each runner
  scaler/                  Custom message loop, job dispatch, reconciliation
  state/                   Thread-safe runner state store
  units/                   CPU/memory string parsing and formatting
scripts/e2e.sh             End-to-end test harness (`just e2e`)
scripts/aws/               Run the e2e harness on a self-terminating EC2 host (`just aws-up`)
config.yaml                Job-to-profile mapping configuration
justfile                   Build, test, lint, run, and e2e recipes
.github/
  actions/read-limits/     Composite action: read cgroup CPU/memory limits
  workflows/
    test-case-10.yaml          10-job matrix (1 high-cpu at #4, 9 low-cpu)
    test-adaptive-scaling.yaml Two-phase adaptive scaling test
    test-stress.yaml           Scale probe that oversubscribes max_runners
```

## Configuration

`config.yaml` maps job display name patterns to resource profiles:

```yaml
github:
  repository_url: "https://github.com/your-org/your-repo"
  scale_set_name: "gh-proxy-runner-scaleset"
  runner_label: "gh-proxy-runner"
  runner_group: "default"

runner:
  image: "ghcr.io/actions/actions-runner:latest"
  max_runners: 6
  work_folder: "_work"
  # host_capacity:       # optional cap on the sum of all runners' limits
  #   cpus: "12"
  #   memory: "7.5g"

profiles:
  high-cpu:
    cpus: "4"
    memory: "8g"
    match_patterns: ["high-cpu*"]
    max_cpus: "8"        # optional per-profile ceiling for adaptive scaling
    max_memory: "16g"
  low-cpu:
    cpus: "1"
    memory: "2g"
    match_patterns: ["low-cpu*"]

default_profile: "low-cpu"

proxy:
  listen_addr: ":8080"

gate:
  enabled: true          # false = best-effort routing (no hook, no resize)
  listen_addr: ":8081"
  wait_timeout: 180s     # longest a job waits for JobStarted (+ capacity)

adaptive:
  enabled: true
  db_path: "metrics.db"
  scale_up_threshold: 0.80
  scale_down_threshold: 0.30
  scale_factor: 1.5
  history_window: 1
  max_cpus: "16"
  max_memory: "32g"
```

**Profiles** are checked in alphabetical order of profile name (YAML map order is not preserved). First matching glob wins. Jobs that don't match any pattern get the `default_profile`.

**Job-start gate** (`gate.enabled`) makes routing a guarantee about limits. GitHub can't be told to give a JIT runner a specific job, so under queue pressure a runner provisioned for a low-cpu job often receives a high-cpu one (17% of jobs in a 60-job stress run). With the gate on, every runner container gets `ACTIONS_RUNNER_HOOK_JOB_STARTED=/opt/gh-proxy/job-started.sh`. GitHub runs that hook before the job's first step; it calls `POST /v1/gate` on the listener (with a per-runner token) and blocks. When the `JobStarted` message names the job the runner actually received, the scaler classifies it, applies the adaptive adjustment, resizes the container with `docker update` if its limits differ, and answers the hook. A non-200 answer (timeout waiting for `JobStarted`, Docker error, no host capacity, listener down) makes the hook exit 1, and GitHub fails the job without running any step. The hook's output appears under **Set up runner** in each job log. Containers are created with `memory-swap` equal to `memory`, so memory can be raised in place and runners don't swap.

**Host capacity** (`runner.host_capacity`, optional) caps the sum of all runners' CPU and memory limits. When set, a resize that grows a container past the cap waits (up to `gate.wait_timeout`) for completions to free room, then fails the job loudly. Leave it unset when profile limits are ceilings rather than reservations (the shipped config's limits add up to far more than the 7.75GiB Docker VM). Independently, startup fails if any profile's `cpus`/`max_cpus` exceeds the CPUs Docker reports, because Docker rejects such limits.

**Adaptive scaling** (`adaptive.enabled`) records each job's CPU/memory usage in a SQLite database (`db_path`), keyed by job display name. At provisioning time, once a job name has `history_window` runs recorded, it averages their utilization (CPU used vs allocated, peak memory vs allocated) and multiplies the last allocation by `scale_factor` when the average is above `scale_up_threshold`, or divides it when below `scale_down_threshold`. CPU and memory scale independently. The profile's `cpus`/`memory` are the floor; `max_cpus`/`max_memory` (per profile, then global) are the ceiling. Runner containers stay alive 15s after the job so the collector can read their cgroup files.

## Prerequisites

- **Docker** — must be running
- **Go** — `go.mod` requires Go 1.27.3; any Go 1.21+ install downloads that toolchain automatically (`GOTOOLCHAIN=auto`)
- **[just](https://github.com/casey/just)** — runs the project recipes (`just` lists them)
- **[gh](https://cli.github.com/)** — authenticated; the e2e harness uses it to dispatch workflows
- **[prek](https://prek.j178.dev/)** — git hooks (`prek install`); `just lint` runs them
- **GitHub PAT** — fine-grained, scoped to the target repository, with **Administration: Read and write** (Metadata: Read is added automatically). Stored in `.env` as `GH_TOKEN` (`cp .env.example .env`, then fill it in)

## Building

```bash
just build        # go build -o bin/gh-proxy ./cmd/all
```

## Running

```bash
just run          # builds, then starts the combined listener + proxy with GH_TOKEN from .env

# Or by hand:
export GITHUB_TOKEN=$(grep GH_TOKEN .env | cut -d= -f2)
./bin/gh-proxy --config config.yaml
```

Logs go to stdout. The system will:
1. Start the HTTP CONNECT proxy on the configured port (`:8080`)
2. Connect to GitHub and create/reuse a runner scale set
3. Pull the runner Docker image if it isn't present locally
4. Create a dedicated bridge network (`gh-proxy-runners`)
5. Begin polling for job messages

## Testing

### End-to-end testing (one command)

The e2e harness does everything: builds the binary, starts the full system,
dispatches the workflow, waits for it to finish, prints per-job results and
runner assignments, and tears everything down (including runner containers).
The verdict is the workflow run's conclusion — exit 0 means the test passed.

```bash
just e2e                          # runs test-case-10
just e2e test-adaptive-scaling
just e2e test-stress --input total_jobs=60   # scale probe with workflow inputs
just e2e-all                      # every e2e workflow in sequence
```

`--input k=v` (repeatable) forwards `workflow_dispatch` inputs to the run.
The harness also samples concurrent runner-container counts every 5 seconds
into `containers.csv` and reports the peak against `max_runners` — a local
signal that catches scaler over-provisioning no workflow assertion can see.

Each run's listener log, run metadata, and downloaded artifacts are saved
under `.e2e/<timestamp>-<workflow>/` for post-mortems.

**Test isolation:** each run starts with a fresh `metrics.db` (the old one
is saved into the run dir). This matters: with `adaptive.enabled`, history
from a previous run makes the adjuster override the static profile limits
that test workflows assert against — e.g. low-cpu jobs get 1.5 CPUs and
`test-case-10` fails its `1.0` expectation. Pass `--keep-metrics` only when
you deliberately want history to accumulate across runs.

**Conventions for adding a new e2e workflow** (what the harness relies on):

1. Trigger with `workflow_dispatch` and target `runs-on: ["gh-proxy-runner"]`.
2. Matrix job `name`s become `JobDisplayName` — they must match a profile's
   `match_patterns` in `config.yaml` to be classified (e.g. `low-cpu-*`).
3. Read limits with the shared composite action
   `./.github/actions/read-limits` (after `actions/checkout`) instead of
   copy-pasting cgroup detection.
4. End with a summary/gate job on `ubuntu-latest` that downloads the result
   artifacts, writes a table to `$GITHUB_STEP_SUMMARY`, and **exits nonzero
   on any failed assertion**. The harness's pass/fail signal is the run
   conclusion, so a test that doesn't gate can never fail.
5. Lint with `go run github.com/rhysd/actionlint/cmd/actionlint@latest
   .github/workflows/*.yaml` (custom runner label is declared in
   `.github/actionlint.yaml`).

Note: `gh workflow run` executes the workflow file from the **remote** ref,
so workflow changes must be committed and pushed before they take effect.
The harness warns when local `.github/` differs from origin. Additionally, a
**new** `workflow_dispatch`-only workflow is not dispatchable at all until its
file exists on the default branch (`main`) — GitHub only registers workflows
from there ("could not find any workflows named ..."). Land the file on
`main` once; after that, dispatching with `--ref <branch>` uses the branch's
version.

### test-case-10 (10 jobs)

1 `high-cpu` (at position #4) + 9 `low-cpu-*` jobs, all with the `["gh-proxy-runner"]` label. Uses a matrix strategy so each job's `name` field becomes its `JobDisplayName` for classification.

Each job self-validates by reading cgroup CPU/memory limits and comparing them against expected values based on its name. Results are uploaded as artifacts. A downstream `summary` job collects all results and publishes a single consolidated markdown table to the GitHub Actions job summary with a pass/fail verdict — making it easy to verify all 10 jobs at a glance.

```bash
just e2e test-case-10

# Or manually, with the system already running:
gh workflow run test-case-10
gh run watch
```

### test-stress (scale probe)

Where `test-case-10` proves correctness at comfortable scale, `test-stress`
deliberately oversubscribes the system to find where it degrades. Defaults:
30 mixed-profile jobs (3 high-cpu evenly interleaved) against
`max_runners: 6` — a 5× oversubscription that forces queueing. Jobs sleep
rather than burn CPU: the stress target is the control plane (provisioning
throughput, routing, capacity accounting), not the host, so it runs fine on
a laptop. Idle jobs also keep the adaptive adjuster at its baseline floor,
so limit assertions stay deterministic with `adaptive.enabled: true`.

```bash
just e2e test-stress                                            # 30 jobs, 3 high-cpu
just e2e test-stress --input total_jobs=60 --input high_cpu_count=6
just e2e test-stress --input job_seconds=60                     # slower churn
```

Each hypothesized scale failure maps to a measured signal:

| Failure mode | Where it shows up |
|---|---|
| Misrouting (jobs aren't pinned to runners; GitHub hands any queued job to any idle runner) | Gate: limit-mismatch count (hard failure) + misrouted-by-name count (report only: with the job-start gate on, those runners were resized). Harness: `misroute=true` / `resized=true` counts and gate wait times from the listener log |
| Serial provisioning latency (each JobAssigned does a GitHub API call + 3 Docker calls on the message loop) | Gate: per-job queue wait (`started_at − created_at`); fails past `max_queue_minutes` |
| Over-provisioning past `max_runners` (the broker can over-assign; the scaler defers jobs past the cap and caps reconcile) | Harness: peak concurrent containers vs `max_runners` from `containers.csv` |
| Starvation/deadlock at saturation (capacity stuck while async cleanup lags) | Jobs never start → run hangs → harness `E2E_TIMEOUT` cancels and fails |
| Container leaks after completion storms | Harness teardown reports leftover containers on the runner network |

The gate hard-fails on: missing results, any wrong-limit job, any
non-success stress job, or a queue wait past the threshold. A failing run
is a *finding*, not a broken test — the summary table and `containers.csv`
say which limit was hit. `test-stress` is intentionally not part of
`just e2e-all`.

**Confirmed findings from the first campaign (2026-07):**

- *Misrouting is real under queue pressure.* Jobs are not pinned to
  runners — GitHub's broker gives the queue-head job to whichever runner
  registers first. With 60 jobs against `max_runners: 6`, 17% of jobs ran
  with the wrong profile's limits (symmetric high/low swaps). Runs that
  route perfectly do so because wave size happens to align with the
  high-cpu interleave; the single-label classify-and-provision design is
  probabilistic, not guaranteed, once jobs queue. **Fixed by the job-start
  gate** (see Configuration): swaps still happen, but the swapped container
  is resized before the first step, so limit mismatches drop to zero.
- *`max_runners` must be sized to real host memory.* Each runner container
  uses ~500-700MB of the Docker VM regardless of its profile limits.
  Oversubscribing the VM (10 runners on 7.75GiB) doesn't error — every job
  silently runs 3-10x slower. `runner.host_capacity` adds opt-in admission
  control on summed limits at gate time; `max_runners` is still the
  control for real per-runner overhead.
- *The listener must report total capacity.* Polling with the remaining
  capacity (`max_runners` − active) sends 0 whenever every slot is busy, and
  the broker then withholds all messages — `JobStarted` included — until a
  completion or a ~50s long-poll timeout. With the job-start gate this
  stalled every held job 35-45s (2026-12-07). The scaler now sends the total
  `max_runners`, like the SDK's own listener.
- *The broker can assign past that capacity.* With the total sent, the
  broker assigned 8 jobs against a capacity of 6 at startup, and the harness
  saw 8 concurrent containers (2026-12-07). The scaler now enforces
  `max_runners` itself: a job assigned while every slot is busy is
  *deferred* (log: `job deferred: at max_runners`) and gets the next free
  slot (`admitting deferred job`); the Statistics reconcile is capped the
  same way.
- *At saturation, the last slot's job can wait 12-23s at the gate.* The
  broker holds that runner's `JobStarted` until the next completion. The
  job still gets correct limits. Sending `max_runners + 1` as the capacity
  header made it worse, so the header stays at `max_runners`.
- *Container stop latency gates slot turnover.* The runner command traps
  SIGTERM so `docker stop` returns in ~1s; without it every completion
  held a capacity slot for Docker's full 10s SIGKILL timeout, capping
  steady-state throughput at ~55% of `max_runners`.

### Verifying correct routing

Check the logs for bind outcomes. The e2e harness saves the log as
`.e2e/<timestamp>-<workflow>/gh-proxy.log` and prints these counts in its
summary; when running by hand, capture stdout
(`./bin/gh-proxy --config config.yaml | tee gh-proxy.log`).

```bash
# One line per job: the runner, what it was provisioned for, the job it
# actually got, and the limits that job runs under
grep 'msg="runner bound"' gh-proxy.log

# Jobs that landed on a runner provisioned for the other class (resized=true
# shows the gate fixed the limits before the first step)
grep 'msg="runner bound".*misroute=true' gh-proxy.log

# Should be empty: binds that failed and the jobs the gate failed
grep -E 'msg="(runner bind failed|gate failed)"' gh-proxy.log
```

Each job's **Set up runner** step also shows the gate's answer, e.g.
`gh-proxy gate: {"job":"high-cpu-1","cpus":"4","memory":"8g","resized":true,...}`.

The proxy also logs every HTTPS tunnel with runner identification:

```
CONNECT tunnel runner_name=runner-high-cpu-xxx profile=high-cpu target=github.com:443
```

### Running e2e on AWS

`scripts/aws/` runs the same e2e harness on a throwaway EC2 host instead of Docker Desktop, so results reflect Linux networking (the proxy identifies every runner by IP) and real cloud CPUs. Defaults: `us-east-1`, `c8g.2xlarge` (Graviton4, 8 vCPU / 16 GiB) on Spot. The scripts refuse to run unless the credentials belong to `AWS_ACCOUNT_ID` in `.env` (or `EXPECTED_ACCOUNT`).

```bash
BUDGET_EMAIL=you@example.com just aws-budget   # once: $50/month AWS Budget with email alerts
just aws-up test-case-10 test-stress:total_jobs=30,high_cpu_count=3
just aws-results                               # list runs; then: just aws-results <run-id>
just aws-down                                  # terminate hosts, delete the token parameter (--all: everything but the budget)
```

Spend guards:

- **Host lifetime.** Each host schedules `shutdown -h +MAX_MINUTES` (default 120) as its first action and launches with shutdown behavior `terminate`, so a forgotten host costs at most about $0.64 at on-demand rates. It also terminates itself as soon as its workflows finish.
- **Budget.** `up.sh` refuses to launch once the account's month-to-date spend reaches `BUDGET_LIMIT_USD` (default 50). AWS Budgets data lags by up to about 12 hours, so the host lifetime is the real brake; the budget alerts by email at 50%, 80%, 100% actual and 100% forecast. The budget is account-wide, not limited to these resources.

The GitHub token (`GITHUB_TOKEN`, else `gh auth token`) is stored as an SSM SecureString and read by the host at boot; it is never put in user data. The host has no inbound access (egress-only security group); use `aws ssm start-session --target <instance-id>` for a shell. Each run uploads `timeline.csv` (seconds from launch request to packages, build, each e2e start/end), `host.txt`, the e2e logs and the `.e2e/` run directories to `s3://gh-runners-proxy-test-results-<account>/<run-id>/` (expires after 30 days).

### Running unit tests

```bash
just test         # go test ./...
just lint         # go vet + prek hooks
```

## How the Proxy Works

The proxy is the core mechanism that makes resource-aware routing possible. It's the link between "we provisioned a container with 4 CPUs" and "we can prove that the high-cpu job actually ran on that container."

### The Problem the Proxy Solves

GitHub's runner protocol is simple: a runner registers, GitHub sends it a job, the runner executes it. All communication is HTTPS from the runner to GitHub — there's no inbound connection for us to intercept. We can't insert ourselves into the GitHub→runner assignment path. But we *can* insert ourselves into the runner→GitHub traffic path by controlling the network.

### Network Architecture

At startup, the system creates a dedicated Docker bridge network (`gh-proxy-runners`). Every runner container is attached to this network. The proxy server binds to port 8080 on the host.

```
┌─────────────────────────────────────────────────────────────┐
│  Docker bridge network: gh-proxy-runners                    │
│                                                             │
│  ┌──────────────┐  ┌──────────────┐  ┌──────────────┐      │
│  │ runner-high-  │  │ runner-low-  │  │ runner-low-  │ ...  │
│  │ cpu-job-1     │  │ cpu-job-2    │  │ cpu-job-3    │      │
│  │ 172.18.0.2    │  │ 172.18.0.3   │  │ 172.18.0.4   │      │
│  │ CPUs: 4       │  │ CPUs: 1      │  │ CPUs: 1      │      │
│  │ Mem: 8GB      │  │ Mem: 2GB     │  │ Mem: 2GB     │      │
│  └──────┬───────┘  └──────┬───────┘  └──────┬───────┘      │
│         │                 │                 │               │
│         ▼                 ▼                 ▼               │
│  ┌──────────────────────────────────────────────────┐       │
│  │          Gateway IP: 172.18.0.1                  │       │
│  │          HTTP CONNECT Proxy (:8080)              │       │
│  └──────────────────────┬───────────────────────────┘       │
└─────────────────────────┼───────────────────────────────────┘
                          │
                          ▼
                   github.com:443
                   (pipelines.actions.githubusercontent.com, etc.)
```

The key trick: when each runner container is created, it's injected with proxy environment variables pointing to the bridge network's gateway IP:

```
https_proxy=http://172.18.0.1:8080
http_proxy=http://172.18.0.1:8080
HTTPS_PROXY=http://172.18.0.1:8080
HTTP_PROXY=http://172.18.0.1:8080
```

On Docker Desktop (macOS/Windows) the bridge gateway doesn't route to the host, so containers get `http://host.docker.internal:8080` instead (`Provisioner.GatewayIP`). There, connections reach the proxy from `127.0.0.1`, not the container IP, so most tunnels log as `CONNECT tunnel (unknown runner)`. Source-IP identification works fully only on Linux hosts.

This forces **all** HTTP/HTTPS traffic from every runner through our proxy. The runner doesn't know it's being proxied — it just follows standard proxy environment variables that virtually all HTTP clients respect.

### Runner Identification via Source IP

When a runner makes an HTTPS request (e.g., to `github.com:443`), it arrives at the proxy as an HTTP CONNECT request. The proxy extracts the source IP from the TCP connection:

```
source IP: 172.18.0.2 → lookup in state store → runner-high-cpu-job-1, profile=high-cpu
```

The **state store** (`internal/state/state.go`) is the shared data structure that connects the scaler and proxy. When the scaler provisions a runner container, it records the container's bridge network IP in the store alongside the runner name, profile, job ID, and job display name. When the proxy receives a connection, it calls `store.GetByContainerIP(sourceIP)` to look up exactly which runner — and which resource profile — is making the request.

This is what a proxy log line looks like:

```
CONNECT tunnel runner_name=runner-high-cpu-job-1 profile=high-cpu job_name=high-cpu target=github.com:443 source_ip=172.18.0.2
```

Every HTTPS connection from every runner is logged with full attribution: which runner, which profile, which job, and where it's connecting. This creates a complete audit trail of runner-to-job assignments.

### HTTP CONNECT Tunnel Mechanism

The proxy implements the [HTTP CONNECT method](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Methods/CONNECT) — the standard way HTTP proxies handle HTTPS traffic:

1. The runner sends `CONNECT github.com:443 HTTP/1.1`
2. The proxy opens a TCP connection to `github.com:443`
3. The proxy responds `HTTP/1.1 200 Connection Established`
4. The proxy hijacks the HTTP connection to get the raw TCP socket
5. Two goroutines shuttle bytes bidirectionally: runner ↔ proxy ↔ GitHub

The proxy never decrypts TLS — it's a transparent tunnel. It can't see the content of requests, but it doesn't need to. The source IP identification tells it everything: which runner is talking, what profile it has, and which job it's running.

### Shared State: The Glue Between Scaler and Proxy

The scaler and proxy run in the same process and share a single thread-safe `state.Store`. The data flow:

```
Scaler                          State Store                       Proxy
  │                                 │                               │
  │  1. Provision runner            │                               │
  │     container_ip=172.18.0.2     │                               │
  │  ──── AddRunner(info) ────────► │                               │
  │                                 │  2. Runner makes HTTPS req    │
  │                                 │ ◄── GetByContainerIP(ip) ──── │
  │                                 │ ─── RunnerInfo ─────────────► │
  │                                 │                               │
  │                                 │     3. Proxy logs:            │
  │                                 │        runner=runner-high-cpu  │
  │                                 │        profile=high-cpu       │
  │                                 │        target=github.com:443  │
  │  4. Job completes               │                               │
  │  ──── Remove(name) ───────────► │                               │
```

The store tracks each runner from provisioning until its container is gone: idle (provisioned, waiting for a job), then busy (executing a job). When the job completes, the runner is removed once its container has stopped. This lets the proxy identify a runner at any point while its container exists.

### Why This Matters

Without the proxy, we'd have no way to verify that our resource-aware provisioning actually works. We could provision a 4-CPU container for a high-cpu job, but GitHub might silently reassign that job to a different runner. The proxy gives us:

1. **Verification** — Every request is logged with the runner's profile, so we can confirm high-cpu jobs always flow through high-cpu runners
2. **Observability** — A real-time view of which runners are active, what profiles they have, and what they're connecting to
3. **Audit trail** — Complete history of all runner-to-GitHub communication with runner/profile attribution

## Key Design Decisions

**Custom message loop instead of `listener.Run()`** — When this was built (SDK v0.1.0), the built-in listener only exposed `HandleDesiredRunnerCount(count int)`, which gives a number, not per-job details. We use `MessageSessionClient.GetMessage()` directly to inspect `JobDisplayName` from each `JobAssigned` message and classify jobs before provisioning. Since SDK v0.5.0, `listener.Run()` passes the whole message to `Scaler.Scale`, so the custom loop could now be replaced; it hasn't been. The loop does not call `AcquireJobs` on `JobAvailable` messages.

**Job-start gate instead of job-to-runner binding** — The scaleset API can't tie a JIT runner to a job (`RunnerScaleSetJitRunnerSetting` has only a name and work folder), and job acquisition is per scale set, so with one shared label any runner may receive any queued job. Rather than fight that, the gate makes the runner fit the job: the documented `ACTIONS_RUNNER_HOOK_JOB_STARTED` hook runs before the first step, and `docker update` changes cgroup limits in place. Every step runs after the resize or not at all. Classification still happens at provision time, so most binds are no-ops; only swapped jobs pay for a resize. Design and alternatives: `docs/superpowers/specs/2026-12-07-guaranteed-job-routing-design.md`.

**Statistics-based reconciliation** — GitHub may assign a different job to a runner than the one from the `JobAssigned` message (JIT configs don't lock runners to specific jobs). The scaler uses `Statistics.TotalAssignedJobs` from each message to detect orphaned jobs and provision additional runners to fill the gap.

**JIT runners** — Each runner is ephemeral. It registers with GitHub, runs one job, and exits. The container is stopped and removed after job completion.

**Bridge network** — All runner containers join a dedicated Docker bridge network. The proxy is reachable via the gateway IP, which is passed to containers as `http_proxy`/`https_proxy`.
