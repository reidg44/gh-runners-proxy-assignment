# Shared settings for the AWS test scripts. Sourced, not executed.
#
# Everything these scripts create is tagged Project=gh-runners-proxy so
# down.sh can find and remove it, and so Cost Explorer can attribute spend.
set -euo pipefail

export AWS_REGION="${AWS_REGION:-us-east-1}"
export AWS_DEFAULT_REGION="$AWS_REGION"
# The account these scripts may touch: EXPECTED_ACCOUNT, else AWS_ACCOUNT_ID
# from .env. Kept out of the repo (it is public).
_ENV_FILE="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/.env"
EXPECTED_ACCOUNT="${EXPECTED_ACCOUNT:-$(grep '^AWS_ACCOUNT_ID=' "$_ENV_FILE" 2>/dev/null | cut -d= -f2- || true)}"

PROJECT_TAG="gh-runners-proxy"
NAME_PREFIX="gh-runners-proxy-test"
ROLE_NAME="$NAME_PREFIX-host"
SG_NAME="$NAME_PREFIX-egress-only"
TOKEN_PARAM="/$PROJECT_TAG/gh-token"
BUDGET_NAME="$NAME_PREFIX-cap"
BUDGET_LIMIT_USD="${BUDGET_LIMIT_USD:-50}"

# Graviton4, 8 vCPU / 16 GiB: fits high-cpu (4 CPU) plus the low-cpu runners
# of test-case-10. Override for per-core speed comparisons (c8i.2xlarge, ...).
INSTANCE_TYPE="${INSTANCE_TYPE:-c8g.2xlarge}"
# Hard ceiling on host lifetime. The instance schedules its own shutdown at
# boot, and shutdown means terminate, so a forgotten host can't run up the
# bill: c8g.2xlarge on-demand is about $0.32/hr, so 120 min ≈ $0.64 worst case.
MAX_MINUTES="${MAX_MINUTES:-120}"
ROOT_GB="${ROOT_GB:-30}"

log()  { printf '\033[1;34m[aws]\033[0m %s\n' "$*" >&2; }
fail() { printf '\033[1;31m[aws] FAIL:\033[0m %s\n' "$*" >&2; exit 1; }

require_account() {
  command -v aws >/dev/null 2>&1 || fail "aws CLI not installed"
  local acct
  acct=$(aws sts get-caller-identity --query Account --output text 2>/dev/null) \
    || fail "AWS credentials not working (aws sts get-caller-identity failed)"
  [ -n "$EXPECTED_ACCOUNT" ] \
    || fail "set AWS_ACCOUNT_ID in .env (or EXPECTED_ACCOUNT) to the account these tests may use"
  [ "$acct" = "$EXPECTED_ACCOUNT" ] \
    || fail "credentials are for account $acct, expected $EXPECTED_ACCOUNT"
  ACCOUNT_ID="$acct"
  RESULTS_BUCKET="${RESULTS_BUCKET:-$NAME_PREFIX-results-$ACCOUNT_ID}"
}

tag_spec() { # tag_spec <resource-type>
  echo "ResourceType=$1,Tags=[{Key=Project,Value=$PROJECT_TAG},{Key=Name,Value=$NAME_PREFIX}]"
}
