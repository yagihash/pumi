#!/usr/bin/env bash
# job-times.sh: the time jobs waited for a runner and the time they ran, per
# runner label, from the GitHub API.
#
#   scripts/job-times.sh -R owner/name -l label [-l label ...] -s YYYY-MM-DD [-u YYYY-MM-DD]
#
# A job counts for a label if the label is one of its `runs-on` labels
# (compared without regard to case). The wait is created_at to started_at, the
# run started_at to completed_at, of the completed jobs that got a runner (not
# skipped, not cancelled while they were queued). Jobs of every attempt of a workflow run
# are counted. The period is that of the creation of workflow runs; GitHub
# returns at most 1000 runs for one query, so split a longer period.
#
# Needs gh (logged in) and jq.
set -euo pipefail

usage() {
  echo "usage: $0 -R owner/name -l label [-l label ...] -s YYYY-MM-DD [-u YYYY-MM-DD]" >&2
  exit 2
}

repo=""
labels=()
since=""
until=""
while getopts "R:l:s:u:h" opt; do
  case "${opt}" in
    R) repo="${OPTARG}" ;;
    l) labels+=("${OPTARG}") ;;
    s) since="${OPTARG}" ;;
    u) until="${OPTARG}" ;;
    *) usage ;;
  esac
done
shift $((OPTIND - 1))
if [ $# -gt 0 ] || [ -z "${repo}" ] || [ "${#labels[@]}" -eq 0 ] || [ -z "${since}" ]; then
  usage
fi
date_re='^[0-9]{4}-[0-9]{2}-[0-9]{2}$'
if ! [[ "${since}" =~ ${date_re} ]] || { [ -n "${until}" ] && ! [[ "${until}" =~ ${date_re} ]]; }; then
  echo "dates are YYYY-MM-DD" >&2
  exit 2
fi
if ! [[ "${repo}" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]]; then
  echo "the repository is owner/name" >&2
  exit 2
fi
if [ -n "${until}" ]; then
  created="${since}..${until}"
else
  created=">=${since}"
fi

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

gh api --paginate -X GET "repos/${repo}/actions/runs" -f per_page=100 -f created="${created}" \
  --jq '.workflow_runs[].id' >"${tmp}/runs"
echo "$(wc -l <"${tmp}/runs" | tr -d ' ') workflow runs" >&2

while read -r run; do
  gh api --paginate -X GET "repos/${repo}/actions/runs/${run}/jobs" -f per_page=100 -f filter=all \
    --jq '.jobs[] | select(.status == "completed" and .conclusion != "skipped" and (.runner_name // "") != ""
        and .started_at != null and .completed_at != null)
      | {labels: [.labels[] | ascii_downcase], created_at, started_at, completed_at}'
done <"${tmp}/runs" >"${tmp}/jobs"

printf '%s\n' "${labels[@]}" | jq -R . | jq -s . >"${tmp}/labels"

jq -rs --slurpfile want "${tmp}/labels" '
  def pct($p): if length == 0 then null else sort | .[((length * $p | ceil) - 1) | if . < 0 then 0 else . end] end;
  def fmt: if . == null then "-" else tostring + "s" end;
  ["label", "jobs", "wait_p50", "wait_p90", "wait_max", "run_p50", "run_p90", "run_max"],
  ($want[0][] as $label
    | [.[] | select(($label | ascii_downcase) as $l | any(.labels[]; . == $l))
        | {wait: ((.started_at | fromdateiso8601) - (.created_at | fromdateiso8601)),
           run: ((.completed_at | fromdateiso8601) - (.started_at | fromdateiso8601))}
        # A job cancelled before it got a runner may have started_at before created_at.
        | select(.wait >= 0 and .run >= 0)] as $jobs
    | [$label, ($jobs | length | tostring)]
      + ([$jobs[].wait] | [pct(0.5), pct(0.9), max] | map(fmt))
      + ([$jobs[].run] | [pct(0.5), pct(0.9), max] | map(fmt)))
  | @tsv
' "${tmp}/jobs" | column -t -s "$(printf '\t')"
