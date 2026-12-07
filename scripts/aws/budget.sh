#!/usr/bin/env bash
# Create (or update) the AWS Budget that caps this experiment's spend.
#
# Usage: BUDGET_EMAIL=you@example.com scripts/aws/budget.sh
#
# Alerts by email at 50%, 80% and 100% of actual spend and at 100% of
# forecast spend. AWS Budgets data lags by up to ~8-12 hours, so this is an
# alarm, not a brake: the real per-run guard is the host's self-terminate
# timer (MAX_MINUTES in common.sh), and up.sh refuses to launch once
# month-to-date spend reaches the limit.
source "$(dirname "$0")/common.sh"
require_account
: "${BUDGET_EMAIL:?set BUDGET_EMAIL to the address that should get budget alerts}"

BUDGET=$(cat <<EOF
{"BudgetName":"$BUDGET_NAME","BudgetLimit":{"Amount":"$BUDGET_LIMIT_USD","Unit":"USD"},
 "TimeUnit":"MONTHLY","BudgetType":"COST"}
EOF
)

notif() { # notif <ACTUAL|FORECASTED> <percent>
  echo "{\"Notification\":{\"NotificationType\":\"$1\",\"ComparisonOperator\":\"GREATER_THAN\",\"Threshold\":$2,\"ThresholdType\":\"PERCENTAGE\"},\"Subscribers\":[{\"SubscriptionType\":\"EMAIL\",\"Address\":\"$BUDGET_EMAIL\"}]}"
}

if aws budgets describe-budget --account-id "$ACCOUNT_ID" --budget-name "$BUDGET_NAME" >/dev/null 2>&1; then
  log "budget $BUDGET_NAME exists; updating limit to \$$BUDGET_LIMIT_USD"
  aws budgets update-budget --account-id "$ACCOUNT_ID" --new-budget "$BUDGET"
else
  log "creating budget $BUDGET_NAME (\$$BUDGET_LIMIT_USD/month) with email alerts"
  aws budgets create-budget --account-id "$ACCOUNT_ID" --budget "$BUDGET" \
    --notifications-with-subscribers \
      "$(notif ACTUAL 50)" "$(notif ACTUAL 80)" "$(notif ACTUAL 100)" "$(notif FORECASTED 100)"
fi
log "done"
