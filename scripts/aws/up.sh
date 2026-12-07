#!/usr/bin/env bash
# Launch one self-terminating EC2 host that runs the e2e harness against
# GitHub and uploads results to S3, then terminates itself.
#
# Usage: scripts/aws/up.sh [workflow[:k=v,k=v] ...]
#   default workflows: test-case-10
#   e.g.  scripts/aws/up.sh test-case-10 test-stress:total_jobs=30,high_cpu_count=3
#
# Env: INSTANCE_TYPE (c8g.2xlarge), MAX_MINUTES (120), SPOT (true),
#      BRANCH (current branch; must be on origin), AWS_REGION (us-east-1).
# Token: GITHUB_TOKEN if set, else `gh auth token`. It goes to an SSM
# SecureString, never into user data.
#
# Results: scripts/aws/results.sh <run-id>
source "$(dirname "$0")/common.sh"
require_account
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"

WORKFLOWS="${*:-test-case-10}"
BRANCH="${BRANCH:-$(git -C "$ROOT" rev-parse --abbrev-ref HEAD)}"
# owner/repo from config.yaml's github.repository_url
REPO="${REPO:-$(awk -F'"' '/repository_url:/ {print $2; exit}' "$ROOT/config.yaml" | sed -E 's#^https://github.com/##; s#/$##')}"
SPOT="${SPOT:-true}"
RUN_ID="$(date -u +%Y%m%dT%H%M%SZ)-$INSTANCE_TYPE"

git -C "$ROOT" ls-remote --exit-code --heads origin "$BRANCH" >/dev/null 2>&1 \
  || fail "branch $BRANCH is not on origin; push it first (the host clones it)"

# ── Spend guard: refuse to launch at or over the budget ─────────────────
SPENT=$(aws budgets describe-budget --account-id "$ACCOUNT_ID" --budget-name "$BUDGET_NAME" \
  --query 'Budget.CalculatedSpend.ActualSpend.Amount' --output text 2>/dev/null) \
  || fail "budget $BUDGET_NAME not found; run scripts/aws/budget.sh first"
awk -v s="$SPENT" -v l="$BUDGET_LIMIT_USD" 'BEGIN { exit !(s + 0 < l + 0) }' \
  || fail "month-to-date spend \$$SPENT has reached the \$$BUDGET_LIMIT_USD cap"
log "month-to-date spend \$$SPENT of \$$BUDGET_LIMIT_USD (Budgets data lags up to ~12h)"

# ── One-time resources (idempotent) ─────────────────────────────────────
if ! aws s3api head-bucket --bucket "$RESULTS_BUCKET" 2>/dev/null; then
  log "creating results bucket $RESULTS_BUCKET"
  if [ "$AWS_REGION" = us-east-1 ]; then
    aws s3api create-bucket --bucket "$RESULTS_BUCKET" >/dev/null
  else
    aws s3api create-bucket --bucket "$RESULTS_BUCKET" \
      --create-bucket-configuration "LocationConstraint=$AWS_REGION" >/dev/null
  fi
  aws s3api put-public-access-block --bucket "$RESULTS_BUCKET" --public-access-block-configuration \
    BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
  aws s3api put-bucket-lifecycle-configuration --bucket "$RESULTS_BUCKET" --lifecycle-configuration \
    '{"Rules":[{"ID":"expire","Status":"Enabled","Filter":{},"Expiration":{"Days":30}}]}'
  aws s3api put-bucket-tagging --bucket "$RESULTS_BUCKET" --tagging "TagSet=[{Key=Project,Value=$PROJECT_TAG}]"
fi

if ! aws iam get-role --role-name "$ROLE_NAME" >/dev/null 2>&1; then
  log "creating IAM role + instance profile $ROLE_NAME (SSM access, token read, results write)"
  aws iam create-role --role-name "$ROLE_NAME" --tags "Key=Project,Value=$PROJECT_TAG" \
    --assume-role-policy-document '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}' >/dev/null
  aws iam attach-role-policy --role-name "$ROLE_NAME" \
    --policy-arn arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore
  aws iam put-role-policy --role-name "$ROLE_NAME" --policy-name test-host --policy-document "$(cat <<EOF
{"Version":"2012-10-17","Statement":[
 {"Effect":"Allow","Action":"ssm:GetParameter","Resource":"arn:aws:ssm:$AWS_REGION:$ACCOUNT_ID:parameter$TOKEN_PARAM"},
 {"Effect":"Allow","Action":["s3:PutObject"],"Resource":"arn:aws:s3:::$RESULTS_BUCKET/*"}]}
EOF
)"
  aws iam create-instance-profile --instance-profile-name "$ROLE_NAME" >/dev/null
  aws iam add-role-to-instance-profile --instance-profile-name "$ROLE_NAME" --role-name "$ROLE_NAME"
  sleep 10   # instance profiles take a moment to become usable by RunInstances
fi

VPC_ID=$(aws ec2 describe-vpcs --filters Name=is-default,Values=true --query 'Vpcs[0].VpcId' --output text)
[ "$VPC_ID" != "None" ] || fail "no default VPC in $AWS_REGION"
SG_ID=$(aws ec2 describe-security-groups --filters "Name=group-name,Values=$SG_NAME" "Name=vpc-id,Values=$VPC_ID" \
  --query 'SecurityGroups[0].GroupId' --output text)
if [ "$SG_ID" = "None" ]; then
  log "creating egress-only security group (no inbound; use SSM Session Manager to get a shell)"
  SG_ID=$(aws ec2 create-security-group --group-name "$SG_NAME" --vpc-id "$VPC_ID" \
    --description "gh-runners-proxy test host: egress only" \
    --tag-specifications "$(tag_spec security-group)" --query GroupId --output text)
fi

TOKEN="${GITHUB_TOKEN:-$(gh auth token 2>/dev/null || true)}"
[ -n "$TOKEN" ] || fail "no GitHub token: set GITHUB_TOKEN or log in with gh"
aws ssm put-parameter --name "$TOKEN_PARAM" --type SecureString --overwrite --value "$TOKEN" >/dev/null

# ── AMI + user data ─────────────────────────────────────────────────────
ARCH=$(aws ec2 describe-instance-types --instance-types "$INSTANCE_TYPE" \
  --query 'InstanceTypes[0].ProcessorInfo.SupportedArchitectures[0]' --output text)
case "$ARCH" in arm64) UARCH=arm64 ;; x86_64) UARCH=amd64 ;; *) fail "unsupported arch $ARCH" ;; esac
AMI=$(aws ssm get-parameter --name "/aws/service/canonical/ubuntu/server/24.04/stable/current/$UARCH/hvm/ebs-gp3/ami-id" \
  --query Parameter.Value --output text)

RUNNER_IMAGE=$(awk '/^[[:space:]]*image:/ {gsub(/"/, "", $2); print $2; exit}' "$ROOT/config.yaml")
USERDATA=$(sed \
  -e "s#__MAX_MINUTES__#$MAX_MINUTES#g" \
  -e "s#__LAUNCH_EPOCH__#$(date +%s)#g" \
  -e "s#__BUCKET__#$RESULTS_BUCKET#g" \
  -e "s#__RUN_ID__#$RUN_ID#g" \
  -e "s#__RUNNER_IMAGE__#$RUNNER_IMAGE#g" \
  -e "s#__TOKEN_PARAM__#$TOKEN_PARAM#g" \
  -e "s#__BRANCH__#$BRANCH#g" \
  -e "s#__REPO__#$REPO#g" \
  -e "s#__WORKFLOWS__#$WORKFLOWS#g" \
  -e "s#__E2E_TIMEOUT__#$(( (MAX_MINUTES - 25) * 60 ))#g" \
  "$(dirname "$0")/userdata.sh.tpl")

MARKET=()
if [ "$SPOT" = true ]; then
  MARKET=(--instance-market-options 'MarketType=spot,SpotOptions={SpotInstanceType=one-time,InstanceInterruptionBehavior=terminate}')
fi

log "launching $INSTANCE_TYPE ($ARCH, spot=$SPOT) in $AWS_REGION; self-terminates after ${MAX_MINUTES}m"
INSTANCE_ID=$(aws ec2 run-instances \
  --image-id "$AMI" --instance-type "$INSTANCE_TYPE" \
  --iam-instance-profile "Name=$ROLE_NAME" --security-group-ids "$SG_ID" \
  --instance-initiated-shutdown-behavior terminate \
  --metadata-options HttpTokens=required \
  --block-device-mappings "DeviceName=/dev/sda1,Ebs={VolumeSize=$ROOT_GB,VolumeType=gp3,DeleteOnTermination=true}" \
  --tag-specifications "$(tag_spec instance)" "$(tag_spec volume)" \
  ${MARKET[@]+"${MARKET[@]}"} \
  --user-data "$USERDATA" \
  --query 'Instances[0].InstanceId' --output text)

log "instance $INSTANCE_ID, run id $RUN_ID"
log "follow:  aws ssm start-session --target $INSTANCE_ID   (then: sudo tail -f /var/log/cloud-init-output.log)"
log "results: scripts/aws/results.sh $RUN_ID"
echo "$RUN_ID $INSTANCE_ID"
