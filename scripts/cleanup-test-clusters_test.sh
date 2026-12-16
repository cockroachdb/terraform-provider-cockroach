#!/usr/bin/env bash
# Tests cleanup-test-clusters.sh against testdata/fake-curl.sh, so no API calls
# are made. The stub decides which key can see which cluster and logs every
# delete, which is what lets the tests assert that a cluster is deleted with
# the key that found it.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"
target=cleanup-test-clusters.sh

work_dir=$(mktemp -d)
trap 'rm -rf "$work_dir"' EXIT

cp testdata/fake-curl.sh "${work_dir}/curl"
chmod +x "${work_dir}/curl"

failures=0

# run_cleanup runs the script over a tracking file holding the given cluster
# IDs and leaves the stub's delete log in $delete_log and the script's status
# in $exit_code.
run_cleanup() {
  local name="$1"
  shift
  local tracking_file="${work_dir}/${name}.tracking"
  delete_log="${work_dir}/${name}.deletes"
  out_file="${work_dir}/${name}.out"

  printf '%s tftest-placeholder\n' "$@" > "$tracking_file"
  : > "$delete_log"

  if PATH="${work_dir}:${PATH}" \
    STUB_DELETE_LOG="$delete_log" \
    CLEANUP_TRACKING_FILE="$tracking_file" \
    bash "$target" > "$out_file" 2>&1; then
    exit_code=0
  else
    exit_code=$?
  fi
}

expect_deletes() {
  local name="$1"
  local want="$2"
  local got
  got=$(sort "$delete_log" | tr '\n' ',' | sed 's/,$//')
  if [[ "$got" == "$want" ]]; then
    echo "ok   ${name} deletes"
  else
    echo "FAIL ${name}: deletes were [${got}], wanted [${want}]"
    cat "$out_file"
    failures=$((failures + 1))
  fi
}

expect_exit() {
  local name="$1"
  local want="$2"
  if [[ "$exit_code" == "$want" ]]; then
    echo "ok   ${name} exit ${exit_code}"
  else
    echo "FAIL ${name}: exited ${exit_code}, wanted ${want}"
    cat "$out_file"
    failures=$((failures + 1))
  fi
}

export COCKROACH_API_KEY=ORD

# A cluster is deleted with whichever key can see it, which is the whole point
# of trying more than one.
COCKROACH_CONTINUUM_API_KEY=CON run_cleanup both-orgs cluster-ord cluster-con
expect_deletes both-orgs "cluster-con CON,cluster-ord ORD"
expect_exit both-orgs 0

# A cluster no key can see is reported and left alone rather than deleted with
# an arbitrary key.
COCKROACH_CONTINUUM_API_KEY=CON run_cleanup unreachable cluster-gone
expect_deletes unreachable ""
expect_exit unreachable 0

# Without the Continuum key the script behaves as it did before that key
# existed.
unset COCKROACH_CONTINUUM_API_KEY
run_cleanup single-org cluster-ord cluster-con
expect_deletes single-org "cluster-ord ORD"
expect_exit single-org 0

# A delete that keeps failing is retried and then reported as a failure.
MAX_RETRIES=2 RETRY_DELAY=0 run_cleanup delete-fails cluster-flaky
expect_deletes delete-fails "cluster-flaky ORD,cluster-flaky ORD"
expect_exit delete-fails 1

if [[ "$failures" -gt 0 ]]; then
  echo "${failures} test(s) failed"
  exit 1
fi
echo "all tests passed"
