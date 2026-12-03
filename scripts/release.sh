#!/bin/sh
set -eu

die() { printf '%s\n' "$*" >&2; exit 1; }

branch=master
version_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
tags=$(git tag --list 'v*' --sort=-version:refname)
last=$(printf '%s\n' "$tags" | awk -v re="$version_re" '$0 ~ re { print; exit }')

tag=${TAG-}
if [ -z "$tag" ]; then
	bump=${BUMP:-patch}
	case "$bump" in patch|minor|major) ;; *) die "Invalid BUMP: $bump (expected patch, minor or major)" ;; esac
	tag=$(printf '%s\n' "${last:-v0.0.0}" | awk -F. -v bump="$bump" '
		{ sub(/^v/, "", $1) }
		bump == "major" { $1++; $2 = $3 = 0 }
		bump == "minor" { $2++; $3 = 0 }
		bump == "patch" { $3++ }
		{ printf "v%d.%d.%d", $1, $2, $3 }
	')
fi
case "$tag" in *[!v0-9.]*) die "Invalid release tag: $tag (expected vX.Y.Z)" ;; esac
printf '%s\n' "$tag" | grep -Eq "$version_re" || die "Invalid release tag: $tag (expected vX.Y.Z)"

case "${1-}" in
	next-version) printf '%s\n' "$tag"; exit ;;
	release) ;;
	*) die "Usage: sh scripts/release.sh next-version|release" ;;
esac

current=$(git branch --show-current)
[ "$current" = "$branch" ] || die "Release only from $branch (current: ${current:-detached HEAD})"
status=$(git status --porcelain)
if [ -n "$status" ]; then
	printf 'Working tree is not clean:\n%s\n' "$status" >&2
	exit 1
fi
if git show-ref --verify --quiet "refs/tags/$tag"; then
	die "Tag $tag already exists"
fi

if [ -n "$last" ]; then
	changes=$(git log --oneline "refs/tags/$last..HEAD" --)
	[ -n "$changes" ] || die "No new commits since $last"
else
	changes=$(git log --oneline HEAD --)
fi
printf 'Release %s (after %s):\n%s\n' "$tag" "${last:-no previous release}" "$changes"
if [ "${YES-}" != 1 ]; then
	printf 'Create the tag and push %s and %s to origin? [y/N] ' "$branch" "$tag"
	read -r answer && [ "$answer" = y ] || die 'Cancelled'
fi

git tag -a "$tag" -m "$tag"
if ! git push --atomic origin "HEAD:refs/heads/$branch" "refs/tags/$tag"; then
	die "Push failed; local tag $tag was kept. Fix the push error and retry the push, or remove the local tag before rerunning make release."
fi
printf 'GitHub Actions will build and publish Simple Backuper %s: https://github.com/dmitry-novozhilov/simple-backuper/actions/workflows/release.yml\n' "$tag"
