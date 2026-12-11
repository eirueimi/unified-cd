#!/bin/sh
# Installs scripts/githooks/{pre-commit,commit-msg} into the shared git hooks
# directory (all worktrees). Does not use core.hooksPath, so Git LFS hooks keep
# working. Refuses to replace a different existing hook unless --force.
set -e
force=0
[ "$1" = "--force" ] && force=1

top=$(git rev-parse --show-toplevel)
common=$(cd "$top" && cd "$(git rev-parse --git-common-dir)" && pwd)
dest="$common/hooks"
mkdir -p "$dest"

conflict=0
for h in pre-commit commit-msg; do
	if [ -e "$dest/$h" ] && ! cmp -s "$top/scripts/githooks/$h" "$dest/$h"; then
		if [ "$force" -eq 1 ]; then
			echo "replacing existing $dest/$h"
		else
			echo "would replace existing, different hook: $dest/$h" >&2
			conflict=1
		fi
	fi
done
if [ "$conflict" -ne 0 ]; then
	echo "re-run with --force to overwrite (merge manually to keep other behavior)" >&2
	exit 1
fi
for h in pre-commit commit-msg; do
	cp "$top/scripts/githooks/$h" "$dest/$h"
	chmod +x "$dest/$h"
	echo "installed $dest/$h"
done
