"""Generate release notes from commits since the previous stable tag."""

from pathlib import Path
import re
import subprocess
import sys


STABLE_TAG = re.compile(r"v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)")
GROUPS = (
    ("New", r"feat|feature|новое"),
    ("Fixes", r"fix|bugfix|исправлено"),
    ("Changes", r"change|changed|refactor|perf|изменено"),
    ("Removed", r"remove|removed|убрано"),
    ("Documentation", r"docs?|документация"),
)


def git(*args, check=True):
    return subprocess.run(
        ["git", *args], check=check, capture_output=True, text=True
    ).stdout.strip()


def main(tag, repo):
    if not STABLE_TAG.fullmatch(tag):
        raise SystemExit(f"Expected a stable tag vX.Y.Z, got {tag!r}")
    base = f"https://github.com/{repo}"
    ref = f"refs/tags/{tag}"
    # Honor a curated release note when provided. Otherwise, summarize commit
    # subjects, as Matterqute does. Exclude old non-semver and prerelease tags.
    curated = Path("docs/releases") / f"{tag}.md"
    if curated.is_file():
        print(curated.read_text(encoding="utf-8").rstrip())
    else:
        stable = [
            name for name in git("tag", "--list").splitlines()
            if STABLE_TAG.fullmatch(name)
        ]
        matches = [arg for name in stable for arg in ("--match", name)]
        prev = git("describe", "--tags", "--abbrev=0", *matches, ref + "^", check=False) if matches else ""
        revision = f"refs/tags/{prev}..{ref}" if prev else ref
        sections = {title: [] for title, _ in GROUPS}
        sections["Other changes"] = []
        for line in git("log", "--no-merges", "--format=%h%x09%s", revision, "--").splitlines():
            sha, _, subject = line.partition("\t")
            for title, prefixes in GROUPS:
                match = re.match(rf"^(?:{prefixes})(?:\([^)]*\))?:\s*", subject, re.IGNORECASE)
                if match:
                    sections[title].append((sha, subject[match.end():]))
                    break
            else:
                sections["Other changes"].append((sha, subject))
        for title, commits in sections.items():
            if commits:
                print(f"## {title}\n")
                for sha, subject in commits:
                    print(f"- {subject} ([{sha}]({base}/commit/{sha}))")
                print()
        if prev:
            print(f"Full changelog: [{prev}…{tag}]({base}/compare/{prev}...{tag})")
    print("\n## Downloads\n")
    print("- **Linux x86_64 CLI**: static binary, no runtime dependencies.")
    print("- **Linux x86_64 GUI**: built on Ubuntu 24.04; requires Qt 6 Widgets at runtime.")
    print("- Check either archive with `sha256sum --ignore-missing -c SHA256SUMS`.")


if __name__ == "__main__":
    main(*sys.argv[1:])
