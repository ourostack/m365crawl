#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
root="$PWD"
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT
mkdir "$tmp/bin"
cat > "$tmp/bin/gh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == "api --paginate --slurp repos/example/project/commits/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/pulls?per_page=100" ]]
printf 'called\n' >> "$API_CALLS"
cat "$PRS"
SH
chmod +x "$tmp/bin/gh"
export PATH="$tmp/bin:$PATH"
export GITHUB_REPOSITORY=example/project GITHUB_ACTOR='dependabot[bot]'
export GITHUB_EVENT_PATH="$tmp/event.json" GITHUB_OUTPUT="$tmp/output"
export RUNNER_TEMP="$tmp" PRS="$tmp/prs.json" API_CALLS="$tmp/calls"

jq -n '{
  action: "completed", repository: {full_name: "example/project"},
  workflow_run: {
    event: "pull_request", conclusion: "success",
    actor: {login: "dependabot[bot]"},
    repository: {full_name: "example/project"},
    head_repository: {full_name: "example/project"},
    path: ".github/workflows/ci.yml",
    head_sha: ("a" * 40), head_branch: "dependabot/go_modules/group"
  }
}' > "$tmp/event-base.json"
jq -n '[[{
  number: 7, state: "open", user: {login: "dependabot[bot]"},
  head: {sha: ("a" * 40), ref: "dependabot/go_modules/group", repo: {full_name: "example/project"}},
  base: {sha: ("b" * 40), ref: "main", repo: {full_name: "example/project"}},
  title: "Synthetic Go update", body: "Synthetic metadata"
}]]' > "$tmp/prs-base.json"

check() {
  local event_filter="$1" pr_filter="$2" expected="$3" calls="$4"
  jq "$event_filter" "$tmp/event-base.json" > "$GITHUB_EVENT_PATH"
  jq "$pr_filter" "$tmp/prs-base.json" > "$PRS"
  : > "$GITHUB_OUTPUT"
  : > "$API_CALLS"
  bash "$root/scripts/dependabot-automerge.sh" > "$tmp/log"
  if [[ "$expected" == ready ]]; then
    grep -qx 'ready=true' "$GITHUB_OUTPUT"
    grep -qx 'pr_number=7' "$GITHUB_OUTPUT"
    jq -e '.pull_request.number == 7 and .pull_request.head.sha == ("a" * 40)' "$tmp/dependabot-pr.json" > /dev/null
  else
    [[ ! -s "$GITHUB_OUTPUT" ]]
  fi
  [[ "$(wc -l < "$API_CALLS" | tr -d '[:space:]')" == "$calls" ]]
}

# Notice the blocked trigger before testing policy decisions.
grep -q '^  workflow_run:' .github/workflows/dependabot-automerge.yml
if grep -q '^  pull_request' .github/workflows/dependabot-automerge.yml; then
  echo "error: auto-merge must run from the trusted workflow_run context" >&2
  exit 1
fi

check . . ready 1
check . '.[0][0].user.login = "ordinary-author"' skip 1
check '.workflow_run.actor.login = "ordinary-author"' . skip 0
check '.workflow_run.event = "push"' . skip 0
check '.workflow_run.event = "workflow_dispatch"' . skip 0
check '.workflow_run.conclusion = "failure"' . skip 0
check '.workflow_run.conclusion = "cancelled"' . skip 0
check '.action = "requested"' . skip 0
check '.workflow_run.path = ".github/workflows/other.yml"' . skip 0
check '.workflow_run.head_repository.full_name = "fork/project"' . skip 0
check '.workflow_run.repository.full_name = "fork/project"' . skip 0
check '.repository.full_name = "fork/project"' . skip 0
check '.workflow_run.head_sha = "../../other"' . skip 0
check . '.[0][0].head.repo.full_name = "fork/project"' skip 1
check . '.[0][0].base.repo.full_name = "fork/project"' skip 1
check . '.[0][0].head.sha = ("c" * 40)' skip 1
check . '.[0][0].head.ref = "other-branch"' skip 1
check . '.[0][0].state = "closed"' skip 1
check . '[[]]' skip 1
check . '.[0] += .[0]' skip 1
GITHUB_ACTOR=ordinary-author check . . skip 0

# Exercise the exact metadata command at its process boundary, with the original
# workflow_run path still exported as it is by the runner's script handler.
check . . ready 1
metadata_command="$(awk '
  /^      - name: Read the update metadata$/ { step = 1; next }
  step && /^        run: \|$/ { body = 1; next }
  body && /^          / { sub(/^          /, ""); print; next }
  body { exit }
' .github/workflows/dependabot-automerge.yml)"
[[ -n "$metadata_command" ]]
cat > "$tmp/bin/node" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == ".dependabot-metadata/dist/index.js" ]]
[[ "$(printenv INPUT_GITHUB-TOKEN)" == synthetic-token ]]
[[ "$(printenv INPUT_SKIP-COMMIT-VERIFICATION)" == false ]]
[[ "$(printenv INPUT_SKIP-VERIFICATION)" == false ]]
jq -e '.pull_request.number == 7' "$GITHUB_EVENT_PATH" > /dev/null
SH
chmod +x "$tmp/bin/node"
GH_TOKEN=synthetic-token bash -e -o pipefail -c "$metadata_command"

# Preserve the existing Go-only patch/minor decision, including mixed major groups.
bash scripts/automerge-eligible.sh --selftest
echo "Dependabot workflow regression tests: ok"
