#!/usr/bin/env python3
"""Bump the fnOS package version in opencode-console-fpk/manifest.

Rules (AGENTS.md):
  * every commit: c += 1
  * every merge to main: b += 1, c = 0
  * a is chosen by the maintainer and never changed automatically

This helper only implements the "merge to main" step: a.b.c -> a.(b+1).0.
It replaces the manifest changelog with the current release summary:
the app center shows only the current version's notes, and historical
entries must not accumulate in the emitted package.
"""

from __future__ import annotations

import argparse
import re
import subprocess
import sys
from pathlib import Path


def parse_args() -> argparse.Namespace:
    repo = Path(__file__).resolve().parents[1]
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--message",
        required=True,
        help="summary of changes since the previous minor version",
    )
    parser.add_argument(
        "--manifest",
        type=Path,
        default=repo / "opencode-console-fpk" / "manifest",
        help="path to the package manifest (default: opencode-console-fpk/manifest)",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="print the new version without writing the manifest",
    )
    return parser.parse_args()


def main() -> int:
    args = parse_args()
    message = " ".join(args.message.split())
    if not message:
        print("error: --message must not be empty", file=sys.stderr)
        return 2

    path: Path = args.manifest
    with path.open("r", encoding="utf-8", newline="") as f:
        text = f.read()

    match = re.search(r"(?m)^version=(\d+)\.(\d+)\.(\d+)[ \t]*$", text)
    if not match:
        print(f"error: no version=a.b.c line in {path}", file=sys.stderr)
        return 1
    if not re.search(r"(?m)^changelog=", text):
        print(f"error: no changelog= line in {path}", file=sys.stderr)
        return 1

    major, minor, _patch = (int(v) for v in match.groups())
    new_version = f"{major}.{minor + 1}.0"
    tag = f"v{new_version}"

    repo = path.resolve().parents[1]
    exists = subprocess.run(
        ["git", "-C", str(repo), "rev-parse", "-q", "--verify", f"refs/tags/{tag}"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    if exists.returncode == 0:
        print(
            f"error: tag {tag} already exists; bump the major/minor version manually",
            file=sys.stderr,
        )
        return 1

    text = text[: match.start()] + f"version={new_version}" + text[match.end() :]
    # 发版前清空旧 changelog，只写本次发布的说明（应用中心只展示当前版本）。
    text = re.sub(r"(?m)^changelog=.*$", "changelog=" + message, text, count=1)

    if args.dry_run:
        print(f"dry-run: version={new_version} (tag {tag})")
        return 0

    with path.open("w", encoding="utf-8", newline="") as f:
        f.write(text)
    print(new_version)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
