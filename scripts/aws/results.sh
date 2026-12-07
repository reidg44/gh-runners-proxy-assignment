#!/usr/bin/env bash
# Download a run's results from S3 and print the timeline and verdicts.
#
# Usage: scripts/aws/results.sh <run-id>   (no argument: list runs)
source "$(dirname "$0")/common.sh"
require_account
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"

if [ $# -eq 0 ]; then
  aws s3 ls "s3://$RESULTS_BUCKET/"
  exit 0
fi
RUN_ID="$1"
DEST="$ROOT/.e2e/aws/$RUN_ID"
mkdir -p "$DEST"
aws s3 cp --recursive --quiet "s3://$RESULTS_BUCKET/$RUN_ID/" "$DEST/"
log "saved to $DEST"

[ -f "$DEST/host.txt" ] && { echo; log "host:"; sed 's/^/  /' "$DEST/host.txt"; }
if [ -f "$DEST/timeline.csv" ]; then
  echo
  log "timeline (seconds since launch request):"
  awk -F, 'NR == 2 { t0 = $2 } NR > 1 { printf "  %-28s %8.1f\n", $1, $2 - t0 }' "$DEST/timeline.csv"
fi
if [ -f "$DEST/verdicts.csv" ]; then
  echo
  log "e2e verdicts (0 = pass):"
  sed 's/^/  /' "$DEST/verdicts.csv"
else
  log "no verdicts yet: the run is still going or failed before e2e (see cloud-init-output.log)"
fi
