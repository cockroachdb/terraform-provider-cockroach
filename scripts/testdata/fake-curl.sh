#!/usr/bin/env bash
# Stands in for curl in cleanup-test-clusters_test.sh, which copies this onto
# PATH as `curl`. It decides which key can see which cluster and logs every
# delete to $STUB_DELETE_LOG, so the test can assert that a cluster is deleted
# with the key that found it.
#
# cluster-ord is visible only to key ORD, cluster-con only to key CON, and
# cluster-gone to neither. cluster-flaky can be read but never deleted.

args=("$@")
url="${args[$((${#args[@]} - 1))]}"
key=""
method="GET"
outfile=""
for ((i = 0; i < ${#args[@]}; i++)); do
  case "${args[i]}" in
    --header) [[ "${args[$((i + 1))]}" == Authorization:* ]] && key="${args[$((i + 1))]##*Bearer }" ;;
    --request) method="${args[$((i + 1))]}" ;;
    --output) outfile="${args[$((i + 1))]}" ;;
  esac
done

id="${url##*/}"
visible=0
[[ "$id" == "cluster-ord" && "$key" == "ORD" ]] && visible=1
[[ "$id" == "cluster-con" && "$key" == "CON" ]] && visible=1
[[ "$id" == "cluster-flaky" && "$key" == "ORD" ]] && visible=1

if [[ "$method" == "DELETE" ]]; then
  echo "${id} ${key}" >> "$STUB_DELETE_LOG"
  if [[ -n "$outfile" ]]; then
    echo '{}' > "$outfile"
  fi
  if [[ "$id" == "cluster-flaky" ]]; then
    printf '500'
  elif [[ "$visible" == 1 ]]; then
    printf '200'
  else
    printf '403'
  fi
  exit 0
fi

if [[ "$visible" != 1 ]]; then
  # Matches real curl --fail without --show-error: exit 22, say nothing.
  exit 22
fi
echo "{\"name\":\"tftest-${id}\",\"state\":\"CREATED\",\"created_at\":\"2026-01-01T00:00:00Z\"}"
