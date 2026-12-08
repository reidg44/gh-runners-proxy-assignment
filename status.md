# Status

Last updated: 2026-12-08

## Where we are

The runner system works on local Docker Desktop. The job-start gate has been merged ([PR #4](https://github.com/reidg44/gh-runners-proxy-assignment/pull/4)): misrouted jobs are held and resized before their first step. The next goal is to run on AWS, cheaper and faster than GitHub-hosted runners and third-party runner services.

## AWS hosting research (done)

Full write-up: [AWS hosting options for GitHub runners](https://claude.ai/artifact/QxyAMmeR2dy3Ew8N5vmfPt).

- **Recommended:** EC2 scaled to zero, one instance per job. A small self-managed pool of stopped, pre-booted Graviton instances serves jobs in 5–15 s at about $2.40 per instance per month while idle (EBS only), and cold Spot launches cover overflow. The scaler, gate and `docker update` resize work unchanged on Linux, and the proxy identifies every runner by IP there.
- **Second track:** Lambda MicroVMs (GA June 2026, arm64 only, up to 8 hours, start from a snapshot in a few seconds). About $1 a month idle, but about 2.8x EC2's per-minute price while running. Open question: can `dockerd` run inside one?
- **Ruled out:** always-on hosts (idle cost), ASG warm pools (no Spot; slow scale-up), Fargate (no privileged Docker, no in-place resize), Lambda functions and Lambda Managed Instances (30/90 minute timeouts, no Docker).

## AWS test harness (written, not yet run)

`scripts/aws/` (`just aws-budget`, `aws-up`, `aws-results`, `aws-down`; see README "Running e2e on AWS") launches a self-terminating `c8g.2xlarge` Spot host in `us-east-1` that runs `scripts/e2e.sh` and uploads a boot-to-e2e timeline to S3. Spend guards: a $50 account-wide AWS Budget with email alerts, `up.sh` refusing to launch at the cap, and a 120-minute self-terminate timer per host.

**Nothing has been created in AWS yet.** The scripts have only been syntax-checked.

## Next steps

1. On a machine with working AWS access, run `aws sso login` (account in `.env` as `AWS_ACCOUNT_ID`, role `AdministratorAccess`, region `us-east-1`). The SSO device-code login doesn't work from the cloud sessions, so use the Mac.
2. Run `BUDGET_EMAIL=<address> just aws-budget`.
3. Run `just aws-up test-case-10`, then `just aws-results <run-id>`, and fix any script bugs.
4. If that passes, run `just aws-up test-stress:total_jobs=30,high_cpu_count=3`.
5. Run `just aws-down` and confirm no instances tagged `Project=gh-runners-proxy` are still running.
6. Then build the stopped-instance pool and measure job start times (stopped pool vs. cold launch) and idle cost.
