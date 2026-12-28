#!/bin/sh
# Prints the id of a run of CI that already tested the tree of HEAD: green, of
# the pull request merged as $GITHUB_SHA, with the same ci.yml. It prints nothing
# when it is not sure, and then CI runs again. It needs GH_TOKEN,
# GITHUB_REPOSITORY and GITHUB_SHA.
#
# The run of a pull request names an artifact after the tree it checked out. The
# tree of its branch would not do: what it tests is the merge with main. Any run
# of a branch can write such a name, so the rest comes from what GitHub records.
set -u

ci=.github/workflows/ci.yml
tree=$(git rev-parse 'HEAD^{tree}') || exit 0
# The head of the pull request that became this commit of main.
head=$(gh api "repos/$GITHUB_REPOSITORY/commits/$GITHUB_SHA/pulls" --jq '.[] | select(.merge_commit_sha == env.GITHUB_SHA
	and .merged_at != null and .base.ref == "main") | .head.sha') || exit 0
[ -n "$head" ] || exit 0
# A branch that changed what CI does is tested again.
ours=$(git rev-parse "HEAD:$ci") || exit 0
theirs=$(gh api "repos/$GITHUB_REPOSITORY/contents/$ci?ref=$head" --jq .sha) || exit 0
[ "$ours" = "$theirs" ] || exit 0
runs=$(gh api "repos/$GITHUB_REPOSITORY/actions/artifacts?name=tree-$tree&per_page=100" \
	--jq '.artifacts[] | select(.expired == false) | .workflow_run.id') || exit 0
for run in $runs; do
	found=$(HEAD_SHA=$head gh api "repos/$GITHUB_REPOSITORY/actions/runs/$run" --jq 'select(.conclusion == "success"
		and .head_sha == env.HEAD_SHA
		and .event == "pull_request" and .path == ".github/workflows/ci.yml"
		and .head_repository.full_name == env.GITHUB_REPOSITORY
		and .repository.full_name == env.GITHUB_REPOSITORY) | .id') || continue
	if [ "$found" = "$run" ]; then
		echo "$run"
		exit 0
	fi
done
