#!/usr/bin/env bash
# Tear down everything the AWS test scripts created.
#
# Usage: scripts/aws/down.sh          terminate test hosts, delete the token parameter
#        scripts/aws/down.sh --all    also delete the IAM role, security group
#                                     and results bucket (the budget is kept)
source "$(dirname "$0")/common.sh"
require_account

IDS=$(aws ec2 describe-instances \
  --filters "Name=tag:Project,Values=$PROJECT_TAG" "Name=instance-state-name,Values=pending,running,stopping,stopped" \
  --query 'Reservations[].Instances[].InstanceId' --output text)
if [ -n "$IDS" ]; then
  log "terminating: $IDS"
  # shellcheck disable=SC2086
  aws ec2 terminate-instances --instance-ids $IDS >/dev/null
  # shellcheck disable=SC2086
  aws ec2 wait instance-terminated --instance-ids $IDS
else
  log "no test hosts running"
fi
aws ssm delete-parameter --name "$TOKEN_PARAM" 2>/dev/null && log "deleted $TOKEN_PARAM" || true

[ "${1:-}" = "--all" ] || exit 0

if aws iam get-role --role-name "$ROLE_NAME" >/dev/null 2>&1; then
  log "deleting IAM role $ROLE_NAME"
  aws iam remove-role-from-instance-profile --instance-profile-name "$ROLE_NAME" --role-name "$ROLE_NAME" 2>/dev/null || true
  aws iam delete-instance-profile --instance-profile-name "$ROLE_NAME" 2>/dev/null || true
  aws iam detach-role-policy --role-name "$ROLE_NAME" --policy-arn arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore
  aws iam delete-role-policy --role-name "$ROLE_NAME" --policy-name test-host
  aws iam delete-role --role-name "$ROLE_NAME"
fi
SG_ID=$(aws ec2 describe-security-groups --filters "Name=group-name,Values=$SG_NAME" \
  --query 'SecurityGroups[0].GroupId' --output text)
[ "$SG_ID" != "None" ] && aws ec2 delete-security-group --group-id "$SG_ID" && log "deleted $SG_NAME"
if aws s3api head-bucket --bucket "$RESULTS_BUCKET" 2>/dev/null; then
  log "deleting bucket $RESULTS_BUCKET (download results first with results.sh)"
  aws s3 rb --force "s3://$RESULTS_BUCKET"
fi
