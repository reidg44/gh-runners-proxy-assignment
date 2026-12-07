#!/bin/bash
# EC2 user data for one self-terminating test host. up.sh fills in the
# __PLACEHOLDERS__. Runs as root on Ubuntu 24.04 arm64/x86_64.
set -uxo pipefail

# Hard lifetime first, before anything can fail: shutdown = terminate.
shutdown -h +__MAX_MINUTES__ "gh-runners-proxy test host lifetime reached"

T0=$(date +%s.%N)
OUT=/var/log/gh-proxy-test
mkdir -p "$OUT"
mark() { echo "$1,$(date +%s.%N)" >> "$OUT/timeline.csv"; }
echo "event,epoch" > "$OUT/timeline.csv"
echo "launch_requested,__LAUNCH_EPOCH__" >> "$OUT/timeline.csv"
mark userdata_start

upload() {
  aws s3 cp --recursive --quiet "$OUT" "s3://__BUCKET__/__RUN_ID__/" || true
}
finish() {
  mark done
  cp /var/log/cloud-init-output.log "$OUT/" 2>/dev/null || true
  upload
  shutdown -h now
}
trap finish EXIT

export DEBIAN_FRONTEND=noninteractive HOME=/root
ARCH=$(dpkg --print-architecture)   # arm64 | amd64

# Docker, git, jq, unzip, gh, AWS CLI
apt-get update -q
apt-get install -y -q docker.io git jq unzip curl sqlite3
curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg -o /usr/share/keyrings/githubcli-archive-keyring.gpg
echo "deb [arch=$ARCH signed-by=/usr/share/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
  > /etc/apt/sources.list.d/github-cli.list
apt-get update -q && apt-get install -y -q gh
AWSARCH=$([ "$ARCH" = arm64 ] && echo aarch64 || echo x86_64)
curl -fsSL "https://awscli.amazonaws.com/awscli-exe-linux-$AWSARCH.zip" -o /tmp/awscli.zip
unzip -q /tmp/awscli.zip -d /tmp && /tmp/aws/install
mark packages_installed

# Go: install the latest stable; GOTOOLCHAIN=auto fetches go.mod's version.
GOVER=$(curl -fsSL 'https://go.dev/dl/?mode=json' | jq -r '.[0].version')
curl -fsSL "https://go.dev/dl/$GOVER.linux-$ARCH.tar.gz" | tar -C /usr/local -xz
export PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=auto GOPATH=/root/go GOCACHE=/root/.cache/go-build
mark go_installed

systemctl enable --now docker
docker pull -q __RUNNER_IMAGE__
mark runner_image_pulled

# Token from SSM (never in user data, which is readable from the console).
export GH_TOKEN=$(aws ssm get-parameter --with-decryption --name "__TOKEN_PARAM__" --query Parameter.Value --output text)
export GITHUB_TOKEN="$GH_TOKEN"

gh auth setup-git   # git uses GH_TOKEN via gh; the token never lands in .git/config
git clone -q --branch "__BRANCH__" "https://github.com/__REPO__.git" /root/repo
cd /root/repo
# Pre-fetch modules and build once so the timed e2e run measures the system, not the toolchain download.
go build -o bin/gh-proxy ./cmd/all
mark built

{
  echo "instance_type=$(curl -fsS -H "X-aws-ec2-metadata-token: $(curl -fsS -X PUT -H 'X-aws-ec2-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token)" http://169.254.169.254/latest/meta-data/instance-type)"
  echo "nproc=$(nproc)"
  echo "mem_kb=$(grep MemTotal /proc/meminfo | awk '{print $2}')"
  echo "kernel=$(uname -r)"
  echo "docker=$(docker version --format '{{.Server.Version}}')"
} > "$OUT/host.txt"

for wf in __WORKFLOWS__; do
  name=${wf%%:*}
  mark "e2e_start_$name"
  # wf may carry inputs: test-stress:total_jobs=30,high_cpu_count=3
  args=()
  if [ "$wf" != "$name" ]; then
    IFS=',' read -ra kvs <<< "${wf#*:}"
    for kv in "${kvs[@]}"; do args+=(--input "$kv"); done
  fi
  E2E_TIMEOUT=__E2E_TIMEOUT__ scripts/e2e.sh "$name" "${args[@]}" > "$OUT/e2e-$name.log" 2>&1
  echo "$name,$?" >> "$OUT/verdicts.csv"
  mark "e2e_end_$name"
  cp -r .e2e "$OUT/" 2>/dev/null || true
  upload
done
