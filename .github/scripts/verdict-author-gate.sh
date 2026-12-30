#!/usr/bin/env bash
# Decide whether the author of a verdict comment may move the agent state
# machine. Called by the gate job of .github/workflows/agent-verdict-apply.yml
# once a marker is found and before any label is read or written. Adapted from
# lolay/nowline's script of the same name.
#
# agent-verdict-apply.yml applies labels with GH_AW_AGENT_TOKEN, a maintainer's
# PAT, so the resulting labeled event carries the PAT owner as actor and passes
# gh-aw's role gate on the next phase, whoever wrote the comment. This script is
# the check on who did.
#
# Trusted authors:
#   - User accounts with admin or write on the repo ("write" includes the
#     maintain role), per the collaborators permission API. author_association
#     isn't used: MEMBER and COLLABORATOR also cover read-only people. gh-aw
#     phase comments land here, since they are posted with GH_AW_GITHUB_TOKEN
#     and so appear as that PAT's owner.
#   - The Copilot coding agent (COPILOT_LOGINS, type Bot), only for the stop
#     verdicts its implement-phase instructions allow (COPILOT_VERDICTS). Its
#     session reads issue text anyone can write, so it gets no verdict that
#     advances the flow or vouches for a PR.
#     Keep COPILOT_LOGINS in sync with copilot-pr-stamp.yml.
#
# github-actions[bot] is deliberately not trusted. gh-aw falls back to it when
# GH_AW_GITHUB_TOKEN is unset, but GitHub starts no workflow for a comment
# posted with GITHUB_TOKEN, so allowing it here would not make that path work.
#
# Inputs (env): COMMENT_AUTHOR, COMMENT_AUTHOR_TYPE, VERDICT, REPO, and GH_TOKEN
# for the permission lookup (GITHUB_TOKEN is enough).
#
# Output: trusted=true|false to stdout and, when set, $GITHUB_OUTPUT. An
# untrusted author is a normal outcome: exit 0, no reply. A failed lookup is
# not: exit 1 with no output, so nothing is applied and the run shows red
# instead of silently dropping a maintainer's verdict.

set -euo pipefail

COPILOT_LOGINS="Copilot copilot-swe-agent[bot]"
COPILOT_VERDICTS="agent-done originator-input maintainer-decide"

: "${COMMENT_AUTHOR:?}" "${COMMENT_AUTHOR_TYPE:?}" "${VERDICT:?}" "${REPO:?}"

in_list() {
  printf '%s' " $2 " | grep -qF " $1 "
}

decide() {
  echo "$2" >&2
  echo "trusted=$1"
  if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
    echo "trusted=$1" >> "$GITHUB_OUTPUT"
  fi
  exit 0
}

if [[ "$COMMENT_AUTHOR_TYPE" == "Bot" ]]; then
  if ! in_list "$COMMENT_AUTHOR" "$COPILOT_LOGINS"; then
    decide false "Bot '$COMMENT_AUTHOR' may not emit verdicts. Ignoring."
  fi
  if ! in_list "$VERDICT" "$COPILOT_VERDICTS"; then
    decide false "Copilot ('$COMMENT_AUTHOR') may only emit: $COPILOT_VERDICTS. Ignoring '$VERDICT'."
  fi
  decide true "Copilot ('$COMMENT_AUTHOR') may emit '$VERDICT'."
fi

err_file=$(mktemp)
trap 'rm -f "$err_file"' EXIT
if ! permission=$(gh api "repos/$REPO/collaborators/$COMMENT_AUTHOR/permission" --jq '.permission' 2>"$err_file"); then
  if grep -qF "(HTTP 404)" "$err_file"; then
    decide false "'$COMMENT_AUTHOR' is not a user GitHub knows (404). Ignoring."
  fi
  echo "::error::Permission lookup for '$COMMENT_AUTHOR' failed; nothing applied. Re-run this job, or add the label by hand." >&2
  cat "$err_file" >&2
  exit 1
fi

case "$permission" in
  admin | write) decide true "'$COMMENT_AUTHOR' has '$permission' permission." ;;
  *) decide false "'$COMMENT_AUTHOR' has '$permission' permission; verdicts need write. Ignoring." ;;
esac
