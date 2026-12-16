#!/usr/bin/env bash
set -euo pipefail

# GitHub Actions log annotations.
log_error()    { echo "::error title=${2:-Error}::$1"; }
log_warning()  { echo "::warning title=${2:-Warning}::$1"; }
log_notice()   { echo "::notice title=${2:-Notice}::$1"; }
log_group()    { echo "::group::$*"; }
log_endgroup() { echo "::endgroup::"; }

# Write to the GitHub Actions step summary (no-op outside CI).
write_summary() {
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
    echo "$1" >> "$GITHUB_STEP_SUMMARY"
  fi
}

# Verify required commands are available.
for cmd in jq curl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    log_error "Required command not found: ${cmd}" "Missing Dependency"
    write_summary "### Cluster Cleanup"$'\n'"**Error:** Required command \`${cmd}\` not found."
    exit 1
  fi
done

TRACKING_FILE="${CLEANUP_TRACKING_FILE:-}"
API_URL="${COCKROACH_SERVER:-https://cockroachlabs.cloud}"
DRY_RUN="${DRY_RUN:-0}"
# Read from the environment so the shell test can exercise the retry path
# without sleeping.
MAX_RETRIES="${MAX_RETRIES:-3}"
RETRY_DELAY="${RETRY_DELAY:-5}"

if [[ -z "${COCKROACH_API_KEY:-}" ]]; then
  log_error "COCKROACH_API_KEY is not set" "Configuration"
  write_summary "### Cluster Cleanup"$'\n'"**Error:** COCKROACH_API_KEY is not set."
  exit 1
fi

# Continuum acceptance tests create clusters in a separate organization, so a
# tracking file can mix IDs that only one of the two keys can see. The API
# doesn't say which org a cluster is in, and fetching one needs a key that can
# already see it, so each key is tried in turn. The alternative is recording
# the org when the tracking file is written, which changes a format the tests
# and this script share.
auth_headers=("Authorization: Bearer ${COCKROACH_API_KEY}")
if [[ -n "${COCKROACH_CONTINUUM_API_KEY:-}" ]]; then
  auth_headers+=("Authorization: Bearer ${COCKROACH_CONTINUUM_API_KEY}")
fi

response_file=$(mktemp)

cleanup_temp_files() {
  rm -f "$response_file"
  if [[ -n "$TRACKING_FILE" && -f "$TRACKING_FILE" ]]; then
    rm -f "$TRACKING_FILE"
    echo "Removed tracking file: ${TRACKING_FILE}"
  fi
}
trap cleanup_temp_files EXIT

echo "=== Cleanup Orphaned Test Clusters ==="
echo "API URL: ${API_URL}"
echo "Tracking file: ${TRACKING_FILE:-<not set>}"
echo "Dry run: ${DRY_RUN}"
echo ""

# delete_cluster deletes a single cluster by ID with retries.
# Arguments: $1=id $2=name $3=index into auth_headers
# Returns: 0 on success, 1 on failure.
delete_cluster() {
  local id="$1"
  local name="$2"
  local auth_header="${auth_headers[$3]}"

  for attempt in $(seq 1 "$MAX_RETRIES"); do
    echo "Deleting ${name} (${id}) [attempt ${attempt}/${MAX_RETRIES}]..."

    local http_code
    http_code=$(curl --silent --output "$response_file" --write-out "%{http_code}" \
      --request DELETE \
      --header "$auth_header" \
      --header "Content-Type: application/json" \
      "${API_URL}/api/v1/clusters/${id}")

    if [[ "$http_code" == "200" || "$http_code" == "404" ]]; then
      echo "  OK (HTTP ${http_code})"
      return 0
    else
      log_error "Failed to delete ${name} (${id}): HTTP ${http_code}" "Cluster Deletion"
      cat "$response_file"
      echo ""
      if [[ "$attempt" -lt "$MAX_RETRIES" ]]; then
        echo "  Retrying in ${RETRY_DELAY}s..."
        sleep "$RETRY_DELAY"
      fi
    fi
  done

  log_error "Giving up on ${name} (${id}) after ${MAX_RETRIES} attempts" "Cluster Deletion"
  return 1
}

# fetch_cluster fetches a single cluster by ID, trying each key until one can
# see it. Results come back in the globals fetch_cluster_json and
# fetch_auth_index so the delete reuses the key that worked; a command
# substitution would run the loop in a subshell and drop the index.
fetch_cluster() {
  local id="$1"
  local i
  fetch_cluster_json=""
  fetch_auth_index=0
  for i in "${!auth_headers[@]}"; do
    # No --show-error: a key that can't see the cluster is the expected case
    # when more than one key is configured, and the loop reports the failure
    # once every key has been tried.
    if fetch_cluster_json=$(curl --silent --fail \
      --header "${auth_headers[$i]}" \
      "${API_URL}/api/v1/clusters/${id}"); then
      fetch_auth_index="$i"
      return 0
    fi
  done
  fetch_cluster_json=""
  return 1
}

# Exit early if no tracking file is configured or present.
if [[ -z "$TRACKING_FILE" ]]; then
  echo "No tracking file configured, nothing to clean up."
  write_summary "### Cluster Cleanup"$'\n'"No tracking file configured. Nothing to clean up."
  exit 0
fi

if [[ ! -f "$TRACKING_FILE" ]]; then
  echo "Tracking file not found, nothing to clean up."
  write_summary "### Cluster Cleanup"$'\n'"Tracking file not found. Nothing to clean up."
  exit 0
fi

target_ids=()
while IFS=' ' read -r id _; do
  if [[ -n "$id" ]]; then
    target_ids+=("$id")
  fi
done < "$TRACKING_FILE"

if [[ ${#target_ids[@]} -eq 0 ]]; then
  echo "Tracking file is empty, nothing to clean up."
  write_summary "### Cluster Cleanup"$'\n'"Tracking file is empty. No orphaned clusters."
  exit 0
fi

log_notice "Found ${#target_ids[@]} tracked cluster(s) to check" "Cluster Cleanup"
echo ""

# Fetch details for each tracked cluster.
log_group "Fetching cluster details"
printf "%-40s %-38s %-12s %s\n" "NAME" "ID" "STATE" "CREATED_AT"
printf "%-40s %-38s %-12s %s\n" "----" "--" "-----" "----------"

clusters_to_delete=()
summary_rows=()

for id in "${target_ids[@]}"; do
  if ! fetch_cluster "$id"; then
    log_warning "Could not fetch cluster ${id} (may already be deleted)" "Cluster Not Found"
    summary_rows+=("| (unknown) | \`${id}\` | — | — | Skipped (not found) |")
    continue
  fi
  cluster_json="$fetch_cluster_json"

  name=$(echo "$cluster_json" | jq -r '.name')
  state=$(echo "$cluster_json" | jq -r '.state')
  created=$(echo "$cluster_json" | jq -r '.created_at')

  printf "%-40s %-38s %-12s %s\n" "$name" "$id" "$state" "$created"

  if [[ "$state" == "DELETED" ]]; then
    echo "  (already deleted, skipping)"
    summary_rows+=("| \`${name}\` | \`${id}\` | ${state} | ${created} | Already deleted |")
    continue
  fi

  clusters_to_delete+=("${id}|${name}|${state}|${created}|${fetch_auth_index}")
done
log_endgroup

echo ""

if [[ ${#clusters_to_delete[@]} -eq 0 ]]; then
  echo "No clusters need deletion."
  write_summary "### Cluster Cleanup"$'\n'"Checked ${#target_ids[@]} tracked cluster(s). No orphans found."
  exit 0
fi

if [[ "$DRY_RUN" == "1" ]]; then
  echo "[DRY RUN] Would delete ${#clusters_to_delete[@]} cluster(s). Exiting."
  write_summary "### Cluster Cleanup (Dry Run)"$'\n'"Would delete ${#clusters_to_delete[@]} cluster(s). No action taken."
  exit 0
fi

# Delete orphaned clusters.
log_group "Deleting ${#clusters_to_delete[@]} cluster(s)"

success_count=0
fail_count=0

for entry in "${clusters_to_delete[@]}"; do
  IFS='|' read -r id name state created auth_index <<< "$entry"

  if delete_cluster "$id" "$name" "$auth_index"; then
    success_count=$((success_count + 1))
    summary_rows+=("| \`${name}\` | \`${id}\` | ${state} | ${created} | Deleted |")
  else
    fail_count=$((fail_count + 1))
    summary_rows+=("| \`${name}\` | \`${id}\` | ${state} | ${created} | **Failed** |")
  fi
done
log_endgroup

echo ""
echo "=== Summary ==="
echo "Deleted: ${success_count}"
echo "Failed:  ${fail_count}"

# Write step summary.
{
  write_summary "### Cluster Cleanup"
  write_summary ""
  write_summary "| Name | ID | State | Created | Outcome |"
  write_summary "|------|-----|-------|---------|---------|"
  for row in "${summary_rows[@]}"; do
    write_summary "$row"
  done
  write_summary ""
  write_summary "**Deleted:** ${success_count} | **Failed:** ${fail_count}"
}

if [[ "$fail_count" -gt 0 ]]; then
  log_error "Failed to delete ${fail_count} cluster(s)" "Cluster Cleanup"
  exit 1
fi
