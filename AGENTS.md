# AGENTS.md

Guidance for coding agents (Claude Code, Codex, Copilot) working in this repository. `CLAUDE.md` imports this file.

## Project Overview

This project implements intelligent GitHub Actions runner assignment via a proxy system. The core problem: GitHub Actions matrix workflows randomly assign runners with the same label — there's no native way to route jobs to specific runners based on hardware requirements (e.g., high-CPU vs low-CPU).

### Architecture

The components run together (combined in `cmd/all/main.go`). Each component can also run standalone via `cmd/listener/main.go` and `cmd/proxy/main.go`.

1. **Listener/Scaler** (`internal/scaler/`) — Uses the [actions/scaleset Go SDK](https://github.com/actions/scaleset) `MessageSessionClient` directly (not `listener.Run()`) to receive per-job details. Classifies jobs by display name using glob patterns, generates JIT runner configs, and provisions Docker containers with matching CPU/memory limits.
2. **Job-start gate** (`internal/gate/`, started by `bootstrap.Setup` when `gate.enabled`) — Plain HTTP listener on `gate.listen_addr` (`:8081`). Each runner's `ACTIONS_RUNNER_HOOK_JOB_STARTED` hook calls `POST /v1/gate` before the job's first step and blocks until the scaler has bound the runner to the job GitHub actually started on it and resized the container. Non-200 → the hook exits 1 → GitHub fails the job with no step run. This is what makes routing a guarantee about limits (spec: `docs/superpowers/specs/2026-12-07-guaranteed-job-routing-design.md`).
3. **HTTP CONNECT Proxy** (`internal/proxy/`) — Intercepts all runner-to-GitHub HTTPS traffic. Identifies runners by container IP via the shared state store and logs runner name, profile, job name, and target host for every tunnel. On Docker Desktop (macOS) containers reach it via `host.docker.internal`, so connections arrive from `127.0.0.1` and most tunnels log as `(unknown runner)`; IP identification works fully only on Linux.

### Internal Packages

- **`internal/bootstrap/`** — Shared entry-point wiring: scaleset client + message session (including 409 stale-session recovery), runner group resolution, scale-set get-or-create, provisioner, adaptive-metrics components, and the scaler itself. `cmd/all` and `cmd/listener` both call `bootstrap.Setup`; construction logic lives here, not in `cmd/`.
- **`internal/config/`** — Loads and validates `config.yaml`. Builds the profile list sorted alphabetically by name (YAML map order isn't kept) for deterministic glob matching. Checks that `default_profile` references an existing profile. Fills gate defaults (`:8081`, `180s`); validates optional `runner.host_capacity` (every profile's `cpus`/`memory`/`max_*` must fit) and exposes it via `Capacity()` (zero = unlimited). `bootstrap` separately fails startup when a profile's CPUs exceed what `docker info` reports.
- **`internal/classifier/`** — Matches `JobDisplayName` against each profile's `match_patterns` using `filepath.Match` (glob). First match wins; falls back to `default_profile`.
- **`internal/state/`** — Thread-safe (`sync.RWMutex`) store tracking `RunnerInfo`: name, container ID/IP, profile, job ID/name (rebound to the job that actually started via `AssignJob`), `ProvisionedFor`/`ProvisionedProfile` (original values, for misroute logs), `GateToken`, allocation, status (idle/busy). Lookup by name or container IP (IP lookups are O(1) via a secondary index — the proxy's per-connection hot path). Per-runner bind state: `Bind` stores a `BindResult` once and releases `WaitBound` callers (the gate); `Remove` releases waiters with an error. `Reserve` atomically checks summed allocations against a `Capacity` (only growth is checked) and returns a channel closed on the next allocation change for waiters. Completed runners are removed, so `ActiveCount` is simply the tracked-runner count.
- **`internal/runner/`** — Docker container lifecycle. Creates containers with `NanoCPUs`/`Memory` limits on a dedicated bridge network (`gh-proxy-runners`). Passes JIT config and proxy URL as env vars; with `GateParams`, also copies the embedded `hooks/job-started.sh` to `/opt/gh-proxy/` (root, 0755, via `CopyToContainer` between create and start — hooks must live outside `/home/runner`) and sets `ACTIONS_RUNNER_HOOK_JOB_STARTED` plus `GH_PROXY_RUNNER_NAME`/`GATE_URL`/`GATE_TOKEN`/`GATE_TIMEOUT`. Creates containers with `MemorySwap = Memory` (Docker refuses to raise memory above memory-swap otherwise); `UpdateResources` resizes in place with both set together. Image: `ghcr.io/actions/actions-runner:latest` (pulled only if not present locally) with `Cmd: ["bash", "-c", ...]` running `/home/runner/run.sh` and `User: "runner"`. A post-job grace period (passed by bootstrap, 15s when adaptive scaling is on, 0 otherwise) keeps containers alive after the runner exits so the metrics collector can read cgroup files; the grace command installs a SIGTERM trap (PID 1 ignores untrapped signals) so `docker stop` interrupts the sleep immediately instead of eating the 10s SIGKILL timeout.
- **`internal/scaler/`** — Custom message loop processing `JobAssigned`, `JobStarted`, `JobCompleted` messages. `handleJobStarted` is the **binding point**: it rebinds the runner's job identity synchronously (so metrics go to the job that really ran — previously a swapped job's usage was recorded under the other job), then, with the gate on, resizes the container to the job's effective profile (classify + adaptive adjustment, shared `effectiveProfile` helper) in a background goroutine — waiting for `host_capacity` room if set — and calls `store.Bind`, which releases the gate. Every bind path ends in `Bind`, so a held job always gets an answer. Logs `runner bound` (`misroute`, `resized`, from/to limits), `runner resized`, `runner bind failed`. Job-completion cleanup waits for an in-flight bind (`awaitBind`) before collecting metrics. Uses `Statistics.TotalAssignedJobs` from each message to detect orphaned jobs (when GitHub assigns a different job to a runner than intended) and provisions additional runners to fill the gap. Synthetic reconcile runners start with an empty job display name on the baseline profile and take on a job identity (and record metrics) when they bind. Bind/resize and job-completion cleanup (metrics collection + container stop) run in goroutines off the message loop (`s.background`); `Run` waits for them before returning. Binds use the run context, so shutdown ends capacity waits at once. The capacity slot (`store.Remove`) is released only *after* the container stop completes — releasing it earlier deadlocks under load, because JIT runners are pre-registered at config-generation time and GitHub assigns jobs to still-registered dying runners (observed live: orphaned assignments, 37-min stall). Fast slot turnover comes from the runner command's SIGTERM trap instead. `GetMessage` failures back off exponentially (1s→30s). `GetMessage` is called with the **total** `max_runners` (the `X-ScaleSetMaxCapacity` header, as in the SDK's own listener) — never `max − active`: sending 0 when all slots are busy makes the broker withhold every message, `JobStarted` included, until a completion or the ~50s long-poll timeout, which stalls every job held at the gate (pinned by `TestGetMessageSendsTotalCapacity`). The broker can still assign past that header (observed live: 8 assignments against 6), so `max_runners` is enforced locally: `handleJobAssigned` defers jobs while every slot is in use (`deferred` FIFO, log `job deferred: at max_runners`), the completion goroutine admits the oldest deferred job after `store.Remove`, and reconcile admits deferred jobs first and never provisions past the cap. `provisionMu` serializes these admission decisions. Reconcile skips pending jobs whose runner name is already taken (a swapped runner keeps its name), using a synthetic `reconcile-N` runner instead.
- **`internal/metrics/`** — Adaptive resource scaling. Three components: `Store` (SQLite-backed history of per-job CPU/memory usage), `DockerCollector` (reads cgroup v2/v1 metrics from containers via `docker exec`), and `Adjuster` (pure function computing adjusted CPU/memory from baseline profile + historical usage; build with `NewAdjuster(cfg.Adaptive)`). Thresholds, scale factor, history window, and ceilings are configured in the `adaptive` section of `config.yaml`.
- **`internal/units/`** — Single owner of CPU/memory string formats ("4", "1.5", "8g", "512m"): `ParseCPU`/`ParseMemory`/`FormatCPU`/`FormatMemory`. No other package parses or formats resource strings.
- **`internal/dockerutil/`** — Shared Docker helpers: `NewClient()` (env + API version negotiation) and `ShortID()` (12-char container IDs for logging).

### Key Design Decisions

- **Custom message loop** — Built when the SDK's (v0.1.0) `listener.Run()` only exposed `HandleDesiredRunnerCount(count)` — a number, not individual job details. We use `MessageSessionClient.GetMessage()` directly to inspect `JobDisplayName` and classify each job. Since v0.5.0, `listener.Run()` hands the full message to `Scaler.Scale`, so the loop could be replaced. The loop never calls `AcquireJobs` on `JobAvailable` messages.
- **Statistics-based reconciliation** — JIT configs don't lock runners to specific jobs. GitHub may send any queued job to any registered runner. The scaler tracks `Statistics.TotalAssignedJobs` and provisions additional runners when there's a deficit vs active runner count.
- **Message acknowledgment before processing** — Matches the official listener pattern. `DeleteMessage` is called before handling events to prevent re-delivery loops.
- **409 conflict handling** — On stale session (409, detected with `errors.Is(err, scaleset.ConflictError)`), the scale set is deleted and recreated to get a fresh session.
- **Job-start gate, not job-to-runner binding** — JIT configs can't name a job and acquisition is per scale set, so any runner may get any queued job. Instead of preventing swaps, the gate holds the job (documented runner hook) and resizes the container (`docker update`) before the first step. Provision-time classification is kept so most binds are no-ops. `gate.enabled: false` restores best-effort routing (identity is still rebound for metrics). Recovery after a listener restart is out of scope: held jobs get 403 and fail loudly.
- **Adaptive scaling at provisioning time** — The adjuster overrides resource values when creating containers, but `config.yaml` profiles remain the source of truth for baselines and floors. This keeps the config clean while allowing runtime optimization. SQLite stores usage history across restarts. The collector reads cgroup files (not Docker stats API) for Kubernetes portability.

## Workflow Expectations

- **Always update documentation** — When making code changes, update relevant documentation (README.md, AGENTS.md, code comments) as part of the same task. Don't wait to be asked.

## Build and Run Commands

Prefer the `justfile` targets:

```bash
just build                        # go build -o bin/gh-proxy ./cmd/all
just test                         # go test ./...
just lint                         # go vet + prek run --all-files
just run                          # start the system (requires Docker + GH_TOKEN in .env)
just e2e                          # full e2e: test-case-10 (see Test Infrastructure)
just e2e test-adaptive-scaling    # full e2e: adaptive scaling
```

Raw equivalents:

```bash
go build -o bin/gh-proxy ./cmd/all
go test ./internal/...
export GITHUB_TOKEN=$(grep GH_TOKEN .env | cut -d= -f2)
./bin/gh-proxy --config config.yaml
gh workflow run test-case-10     # 10 jobs: 1 high-cpu at #4, 9 low-cpu
go vet ./internal/...
prek run --all-files
```

## Configuration

`config.yaml` maps job display name glob patterns to resource profiles. Profiles are checked alphabetically by profile name — first match wins.

The `GITHUB_TOKEN` env var must be set for `cmd/all` and `cmd/listener` (fine-grained PAT scoped to this repo with Administration: read/write; `admin:org` is only needed for org-level `repository_url`s); it is checked in `bootstrap.Setup`, not config validation, so the standalone proxy doesn't require it. The `.env` file in the repo root stores it as `GH_TOKEN` (copy `.env.example` to `.env` and fill it in). The proxy listens on `:8080` (`proxy.listen_addr` in `config.yaml`); the gate on `:8081` (`gate.listen_addr`). Containers reach both via `host.docker.internal` on Docker Desktop, the bridge gateway IP on Linux.

## Test Infrastructure

**Run e2e tests with `just e2e <workflow>`** — `scripts/e2e.sh` handles preflight checks (Docker, gh auth, config), builds and starts the system, dispatches the workflow, waits for the conclusion, prints per-job results plus runner assignments, and tears down. Exit 0 = pass. Logs/artifacts land in `.e2e/<timestamp>-<workflow>/`. `--input k=v` (repeatable) forwards `workflow_dispatch` inputs. The harness also samples concurrent runner-container counts every 5s into `containers.csv` and reports the peak vs `max_runners` — catches reconcile over-provisioning, which no workflow assertion can see — and summarizes the gate from the listener log: binds, `misroute=true`, `resized=true`, bind/gate failures, and gate wait mean/max. On macOS the harness self-wraps in `caffeinate -i` — a host suspend mid-run freezes Docker and fakes a scaler deadlock (runners exit on stale broker sessions, jobs orphan). Note `gh workflow run` uses the workflow file from the **remote** ref — workflow edits need commit+push before they take effect (the harness warns about this).

**AWS runs:** `just aws-up [workflow[:k=v,...] ...]` (`scripts/aws/up.sh`) launches a self-terminating EC2 host (default `c8g.2xlarge` Spot, `us-east-1`, only in the account named by `AWS_ACCOUNT_ID` in `.env`) that installs Docker/Go/gh, clones the current branch (must be pushed), runs `scripts/e2e.sh` for each workflow, uploads results to S3 and terminates. Guards: host schedules its own shutdown (`MAX_MINUTES`, default 120, shutdown = terminate), and `up.sh` refuses to launch once the account-wide `$50` budget (`just aws-budget`) is reached. Token goes through SSM SecureString, never user data. `just aws-results <run-id>` prints the boot→build→e2e timeline; `just aws-down [--all]` cleans up.

**Test isolation:** every e2e run starts with a fresh `metrics.db` (previous one saved into the run dir); `--keep-metrics` opts out. Leftover adaptive history otherwise makes the adjuster override static profile limits and fail tests that assert baseline values (observed live: low-cpu jobs provisioned at 1.5 CPUs against a 1.0 expectation).

Three manually-triggered workflows (`workflow_dispatch`):

- **`test-case-10.yaml`** — 10-job matrix: 1 `high-cpu` (at position #4) + 9 `low-cpu-*`, all using `["gh-proxy-runner"]` label. Each job reads cgroup CPU/memory limits (via the shared `./.github/actions/read-limits` composite action), validates against expected values, and uploads results as an artifact. A downstream `summary` job collects all artifacts and publishes a single consolidated markdown table to the GitHub Actions job summary with a pass/fail verdict.
- **`test-stress.yaml`** — Scale probe: a `prepare` job generates a dynamic mixed-profile matrix (inputs: `total_jobs` default 30, `high_cpu_count` default 3, `job_seconds`, `max_queue_minutes`) that oversubscribes `max_runners`. Jobs sleep (control-plane stress, not host stress; idle usage also keeps the adaptive adjuster at its baseline floor so exact-limit assertions stay deterministic) and only *record* results with `fail-fast: false`, so one mismatch doesn't destroy the dataset. The `gate` job aggregates limit mismatches (hard failure), misroutes by name (job class vs `runner.name` class — report only, since the job-start gate resizes those runners), non-success conclusions, and per-job queue waits from the jobs API, and exits nonzero on any violation. A failing run is a finding — see README "test-stress" for the failure-mode → signal map. Deliberately excluded from `just e2e-all`.
- **`test-adaptive-scaling.yaml`** — Two-phase test: phase 1 stresses CPU/memory under `low-cpu` baseline, a `settle` job waits 30s for the listener to record phase-1 metrics, phase 2 verifies the adaptive system provisioned higher limits. Requires `adaptive.enabled: true` and `adaptive.history_window: 1` in config, and a fresh `metrics.db` (the harness enforces all three). Summary job reports baseline vs adjusted limits.

**Conventions for new e2e workflows** (documented in README "End-to-end testing"): matrix job names must match profile `match_patterns`; use the `read-limits` composite action instead of copy-pasting cgroup detection; always end with a gate job that exits nonzero on failed assertions — the harness's verdict is the run conclusion. Lint with actionlint (`go run github.com/rhysd/actionlint/cmd/actionlint@latest .github/workflows/*.yaml`; custom label declared in `.github/actionlint.yaml`).

Manual verification (when not using the harness): check the `summary` job's GitHub Actions summary for the consolidated table. Also check logs for `runner_name=runner-high-cpu-*` on high-cpu jobs and `runner_name=runner-low-cpu-*` on low-cpu jobs. Zero mismatches = success.

## Environment

- **Go version** — `go 1.27.3` in `go.mod` (raised by `scaleset` v0.5.0) (uses `GOTOOLCHAIN=auto` to auto-download)
- **Key dependencies** — `github.com/actions/scaleset v0.5.0`, `github.com/moby/moby/client v0.6.3` + `github.com/moby/moby/api v1.57.0` (the Docker SDK's module paths since Moby v29; `github.com/docker/docker` stopped at v28.5.2 and carries daemon-side advisories with no fix), `github.com/spf13/cobra`, `gopkg.in/yaml.v3`
- **Prek** — Configured via `.pre-commit-config.yaml` with betterleaks (secret scanning) and standard hooks (trailing whitespace, YAML validation, large file check). Install: `prek install` (don't blindly `prek autoupdate`: it picks betterleaks v2 release candidates). Run manually: `prek run --all-files`.
