#!/usr/bin/env bash
set -euo pipefail

# workflow_run has no pull_request payload. Re-read the current PR from GitHub,
# binding it to this run before handing data (never code) to fetch-metadata.
if [[ "$GITHUB_ACTOR" != 'dependabot[bot]' ]] || ! jq -e --arg repo "$GITHUB_REPOSITORY" '
  .action == "completed" and
  .repository.full_name == $repo and
  .workflow_run.event == "pull_request" and
  .workflow_run.conclusion == "success" and
  .workflow_run.actor.login == "dependabot[bot]" and
  .workflow_run.repository.full_name == $repo and
  .workflow_run.head_repository.full_name == $repo and
  .workflow_run.path == ".github/workflows/ci.yml" and
  (.workflow_run.head_sha | test("^[0-9a-f]{40}$"))
' "$GITHUB_EVENT_PATH" > /dev/null; then
  echo "not eligible: not a successful same-repository Dependabot pull request CI run"
  exit 0
fi

sha="$(jq -r '.workflow_run.head_sha' "$GITHUB_EVENT_PATH")"
branch="$(jq -r '.workflow_run.head_branch' "$GITHUB_EVENT_PATH")"
prs="$(gh api --paginate --slurp "repos/$GITHUB_REPOSITORY/commits/$sha/pulls?per_page=100" |
  jq --arg repo "$GITHUB_REPOSITORY" --arg sha "$sha" --arg branch "$branch" '
    [.[][] | select(
      .state == "open" and
      .user.login == "dependabot[bot]" and
      .head.repo.full_name == $repo and .base.repo.full_name == $repo and
      .head.sha == $sha and .head.ref == $branch and
      (.number | type == "number" and . > 0 and floor == .)
    )]
  ')"
if [[ "$(jq 'length' <<< "$prs")" != 1 ]]; then
  echo "not eligible: no unique current same-repository Dependabot pull request for this head"
  exit 0
fi

jq '{pull_request: .[0]}' <<< "$prs" > "$RUNNER_TEMP/dependabot-pr.json"
{
  echo "pr_number=$(jq -r '.[0].number' <<< "$prs")"
  echo "ready=true"
} >> "$GITHUB_OUTPUT"
