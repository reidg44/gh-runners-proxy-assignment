# GitHub runner proxy — project commands. Run `just` to list.

set shell := ["bash", "-cu"]

default:
    @just --list

# Build the combined listener+proxy binary
build:
    go build -o bin/gh-proxy ./cmd/all

# Run unit tests
test:
    go test ./...

# Vet + hooks (secret scan, whitespace, yaml)
lint:
    go vet ./...
    prek run --all-files

# Start the system locally (requires Docker running + GH_TOKEN in .env)
run: build
    GITHUB_TOKEN=$(grep '^GH_TOKEN' .env | cut -d= -f2) ./bin/gh-proxy --config config.yaml

# Run one e2e test: build + start system + dispatch workflow + report verdict (--keep-metrics to keep adaptive history)
e2e workflow="test-case-10" *flags="":
    scripts/e2e.sh {{workflow}} {{flags}}

# Run every e2e workflow in sequence
e2e-all:
    just e2e test-case-10
    just e2e test-adaptive-scaling

# AWS: create/update the $50 spend budget with email alerts (needs BUDGET_EMAIL)
aws-budget:
    scripts/aws/budget.sh

# AWS: launch a self-terminating EC2 host that runs e2e workflows (default test-case-10)
aws-up *workflows="":
    scripts/aws/up.sh {{workflows}}

# AWS: download and summarize a run's results (no id: list runs)
aws-results run_id="":
    scripts/aws/results.sh {{run_id}}

# AWS: terminate test hosts (--all also removes role, security group, bucket)
aws-down *flags="":
    scripts/aws/down.sh {{flags}}
