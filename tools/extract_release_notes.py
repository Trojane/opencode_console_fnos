#!/usr/bin/env python3
"""Build a Markdown GitHub Release body from docs/修改记录.md.

The release workflow calls this after the FPK is built and before
softprops/action-gh-release uploads it, so every Release gets the same
headings, lists and links instead of a bare commit message.

By default developer-only bullets (验证 / 产物 / 影响文件) are removed;
pass --full to keep the complete section.
"""

from __future__ import annotations

import argparse
import os
import re
import sys
from pathlib import Path
from urllib.parse import quote

REPO = Path(__file__).resolve().parents[1]
DEFAULT_DOC = REPO / "docs" / "修改记录.md"
SKIP_LABELS = ("验证", "产物", "影响文件")


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--version",
        required=True,
        help="version to extract, e.g. 1.2.6 (a leading v is ignored)",
    )
    parser.add_argument(
        "--doc",
        type=Path,
        default=DEFAULT_DOC,
        help="path to 修改记录.md (default: docs/修改记录.md)",
    )
    parser.add_argument(
        "--output",
        type=Path,
        default=Path("release-notes.md"),
        help="output Markdown path, or - for stdout",
    )
    parser.add_argument(
        "--repo",
        default=os.environ.get("GITHUB_REPOSITORY", ""),
        help="owner/repo for the full-changelog link (default: GITHUB_REPOSITORY)",
    )
    parser.add_argument(
        "--tag",
        default="",
        help="tag used in the full-changelog link (default: v<version>)",
    )
    parser.add_argument(
        "--full",
        action="store_true",
        help="keep 验证 / 产物 / 影响文件 bullets",
    )
    return parser.parse_args()


def find_section(
    lines: list[str], version: str
) -> tuple[int, int, str] | None:
    heading = re.compile(
        rf"^##\s+{re.escape(version)}(?:\s+(.*))?$"
    )
    start = -1
    date = ""
    for index, line in enumerate(lines):
        match = heading.match(line)
        if match:
            start = index
            tail = (match.group(1) or "").strip()
            date = re.sub(r"^[—–-]\s*", "", tail).strip()
            break
    if start < 0:
        return None

    end = len(lines)
    for index in range(start + 1, len(lines)):
        if lines[index].startswith("## "):
            end = index
            break
    return start, end, date


def strip_developer_bullets(lines: list[str]) -> list[str]:
    kept: list[str] = []
    skipping = False
    for line in lines:
        if line.startswith("- **") and any(
            line.startswith(f"- **{label}**：") for label in SKIP_LABELS
        ):
            skipping = True
            continue
        if skipping:
            if line.startswith(("  ", "\t")):
                continue
            if not line.strip():
                skipping = False
                kept.append("")
                continue
            if line.startswith(("- ", "* ", "+ ", "### ", "## ")):
                skipping = False
            else:
                continue
        kept.append(line)
    normalized: list[str] = []
    for line in kept:
        if line.startswith("### ") and normalized and normalized[-1].strip():
            normalized.append("")
        normalized.append(line)
    while normalized and not normalized[-1].strip():
        normalized.pop()
    return normalized


def main() -> int:
    args = parse_args()
    version = args.version.strip()
    if version.startswith("v"):
        version = version[1:]

    doc: Path = args.doc
    if not doc.is_file():
        print(f"error: {doc} not found", file=sys.stderr)
        return 1

    lines = doc.read_text(encoding="utf-8").splitlines()
    section = find_section(lines, version)
    if section is None:
        available = re.findall(r"(?m)^##\s+(\d+\.\d+\.\d+)\b", "\n".join(lines))
        print(
            f"error: no section for {version} in {doc}; "
            f"available: {', '.join(available[:12])}",
            file=sys.stderr,
        )
        return 1

    start, end, date = section
    body = lines[start + 1 : end]
    while body and not body[0].strip():
        body.pop(0)
    while body and (not body[-1].strip() or body[-1].strip() == "---"):
        body.pop()
    if not args.full:
        body = strip_developer_bullets(body)
    if not any(line.strip() for line in body):
        print(f"error: section {version} is empty", file=sys.stderr)
        return 1

    output: list[str] = [f"## OpenCode 控制台 v{version}"]
    if date:
        output += ["", f"> 发布日期：{date}"]
    output += [""] + body

    repo = args.repo.strip()
    tag = args.tag.strip() or f"v{version}"
    if repo:
        doc_url = (
            f"https://github.com/{repo}/blob/{quote(tag, safe='')}/"
            f"docs/{quote('修改记录.md')}"
        )
        output += ["", "---", "", f"完整修改记录：[docs/修改记录.md]({doc_url})"]

    text = "\n".join(output).rstrip() + "\n"
    if str(args.output) == "-":
        sys.stdout.write(text)
        return 0

    args.output.parent.mkdir(parents=True, exist_ok=True)
    with args.output.open("w", encoding="utf-8", newline="\n") as handle:
        handle.write(text)
    print(f"wrote {args.output} ({len(text.encode('utf-8'))} bytes)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
