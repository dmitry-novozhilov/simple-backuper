#!/bin/sh
set -eu

die() { printf '%s\n' "$*" >&2; exit 1; }

branch=master
version_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
tags=$(git tag --list 'v*' --sort=-version:refname)
last=$(printf '%s\n' "$tags" | awk -v re="$version_re" '$0 ~ re { print; exit }')

mode=${1-}
case "$mode" in
	next-version|release|rerelease) ;;
	*) die "Usage: sh scripts/release.sh next-version|release|rerelease" ;;
esac

tag=${TAG-}
if [ "$mode" = rerelease ]; then
	tag=${tag:-$last}
	[ -n "$tag" ] || die "No release tags to move"
fi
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

if [ "$mode" = next-version ]; then
	printf '%s\n' "$tag"
	exit
fi

current=$(git branch --show-current)
[ "$current" = "$branch" ] || die "Release only from $branch (current: ${current:-detached HEAD})"
status=$(git status --porcelain)
if [ -n "$status" ]; then
	printf 'Working tree is not clean:\n%s\n' "$status" >&2
	exit 1
fi
ref="refs/tags/$tag"
if [ "$mode" = rerelease ]; then
	old=$(git rev-parse --verify "$ref") || die "Tag $tag is missing locally; fetch tags from origin"
	old_commit=$(git rev-parse --verify "$ref^{commit}")
	head=$(git rev-parse HEAD)
	[ "$old_commit" != "$head" ] || die "Tag $tag already points at HEAD; use the existing-tag workflow instead"
	git merge-base --is-ancestor "$old_commit" "$head" || die "Tag $tag is not an ancestor of HEAD"
	remote=$(git ls-remote --refs origin "$ref") || die "Could not check tag $tag on origin"
	remote_oid=$(printf '%s\n' "$remote" | cut -f1)
	[ "$remote_oid" = "$old" ] || die "Tag $tag on origin does not match the local tag; check both before retrying"
	printf 'Move %s from %s to %s:\n' "$tag" "$(git rev-parse --short "$old_commit")" "$(git rev-parse --short "$head")"
	git log --oneline "$old_commit..$head" --
	if [ "${YES-}" != 1 ]; then
		printf 'Move the existing tag and push %s and %s to origin? [y/N] ' "$branch" "$tag"
		read -r answer && [ "$answer" = y ] || die 'Cancelled'
	fi
	git tag -fa "$tag" -m "$tag" "$head"
	new=$(git rev-parse --verify "$ref")
	if ! git push --atomic --force-with-lease="$ref:$old" origin "$head:refs/heads/$branch" "$new:$ref"; then
		# Restore the local tag only if it still points at our replacement.
		git update-ref "$ref" "$old" "$new" || die "Push failed and the local tag changed; check $tag locally and on origin"
		die "Push failed; local tag $tag restored. Check the tag on origin before retrying."
	fi
	printf 'GitHub Actions will build and publish Simple Backuper %s: https://github.com/dmitry-novozhilov/simple-backuper/actions/workflows/release.yml\n' "$tag"
	exit
fi
if git show-ref --verify --quiet "$ref"; then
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
