#!/usr/bin/env bash
#
# The rule behind ci.yml's required `ci-ok` check: every job must have succeeded.
#
#   GATE     result of the merge queue's gate job ("skipped" outside the queue)
#   SKIPPED  "true" when the gate proved this exact tree already passed on the pull request
#
#   scripts/require-jobs.sh lint=success test=failure ...   exits 1 and names each job that didn't pass
#   scripts/require-jobs.sh --selftest
set -euo pipefail

require() {
  local pair name result bad=0
  if [[ $# -eq 0 ]]; then
    echo "error: no jobs given" >&2
    return 1
  fi
  if [[ "${GATE:-}" != success && "${GATE:-}" != skipped ]]; then
    echo "error: gate: ${GATE:-no result}" >&2
    bad=1
  fi
  for pair in "$@"; do
    name="${pair%%=*}"
    result="${pair#*=}"
    if [[ "$result" == success ]]; then
      continue
    fi
    # Only a gate that proved the tree was already tested may leave a job skipped.
    if [[ "$result" == skipped && "${GATE:-}" == success && "${SKIPPED:-}" == true ]]; then
      continue
    fi
    echo "error: $name: ${result:-no result}" >&2
    bad=1
  done
  return "$bad"
}

selftest() {
  local self job other result args
  local jobs=(lint test e2e release-check)
  self="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"
  # expect pass|fail GATE SKIPPED job=result...
  expect() {
    local want="$1" got=pass
    GATE="$2" SKIPPED="$3" "$self" "${@:4}" >/dev/null 2>&1 || got=fail
    if [[ "$got" != "$want" ]]; then
      echo "error: selftest: expected $want for gate=$2 skipped=$3 ${*:4}" >&2
      exit 1
    fi
  }
  expect pass skipped "" lint=success test=success e2e=success release-check=success
  expect pass success true lint=skipped test=skipped e2e=skipped release-check=skipped
  expect fail failure "" lint=success test=success e2e=success release-check=success
  expect fail skipped ""
  # Each job in turn, wherever it is in the list: one bad result fails the check.
  for job in "${jobs[@]}"; do
    for result in failure cancelled skipped ""; do
      args=()
      for other in "${jobs[@]}"; do
        if [[ "$other" == "$job" ]]; then args+=("$other=$result"); else args+=("$other=success"); fi
      done
      expect fail skipped "" "${args[@]}"
    done
    args=()
    for other in "${jobs[@]}"; do
      if [[ "$other" == "$job" ]]; then args+=("$other=failure"); else args+=("$other=skipped"); fi
    done
    expect fail success true "${args[@]}"
  done
  echo "require-jobs selftest: ok"
}

if [[ "${1:-}" == --selftest ]]; then
  selftest
  exit 0
fi
require "$@"
