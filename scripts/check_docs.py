#!/usr/bin/env python3
"""离线检查仓库 Markdown 的本地链接、标题锚点、源码行号和本机路径。"""

import posixpath
import re
import subprocess
import sys
from pathlib import Path
from urllib.parse import unquote, urlsplit


ROOT = Path(__file__).resolve().parents[1]
LOCAL_PATH = re.compile(
    r"(?i)(?<![\w/])(?:file:/+|/(?:Users|home|Volumes|private/var/folders)/|~/|[a-z]:[\\/])"
)
FENCE = re.compile(r"^\s*(?:>\s*)*(`{3,}|~{3,})")
HEADING = re.compile(r"^ {0,3}#{1,6}\s+(.+?)\s*$")
# 行内链接、图片和引用式链接定义。支持尖括号包裹的带空格路径，以及文件名中的括号。
LINK = re.compile(r"(?:\]\(\s*|^ {0,3}\[[^\]]+\]:\s*)(?:<([^>]+)>|((?:[^\s()]|\([^()]*\))+))")
REFERENCE = re.compile(r"\[([^\]]+)\]\[([^\]]*)\]")
DEFINITION = re.compile(r"^ {0,3}\[([^\]]+)\]:\s*\S")
LINE_ANCHOR = re.compile(r"L(\d+)(?:-L(\d+))?")


def markdown(path):
    return path.lower().endswith((".md", ".markdown"))


def prose(lines):
    """代码块和行内代码中的链接示例不参与解析。"""
    fence = None
    for number, line in enumerate(lines, 1):
        marker = FENCE.match(line)
        if marker:
            if not fence:
                fence = marker[1]
            elif marker[1].startswith(fence) and not line[marker.end():].strip():
                fence = None
            continue
        if not fence:
            yield number, line


def headings(lines):
    anchors = set()
    for _, line in lines:
        match = HEADING.match(line)
        if not match:
            continue
        text = re.sub(r"\[([^\]]+)\]\([^)]+\)", r"\1", match[1])
        text = re.sub(r"\s+#+$", "", text)
        base = re.sub(r"[^\w -]", "", text.strip().lower()).replace(" ", "-")
        slug = base
        suffix = 0
        while slug in anchors:
            suffix += 1
            slug = f"{base}-{suffix}"
        anchors.add(slug)
    return anchors


def check(root, files, untracked=frozenset()):
    # 用 Git 路径集合做大小写敏感匹配，避免 macOS 本机通过、Linux CI 失败。
    paths = set(files)
    dirs = {parent.as_posix() for name in paths for parent in Path(name).parents}
    docs = {}
    anchors = {}
    errors = []
    for name in sorted(paths):
        if not markdown(name):
            continue
        lines = (root / name).read_text(encoding="utf-8").splitlines()
        for number, line in enumerate(lines, 1):
            if LOCAL_PATH.search(line):
                errors.append((name, number, "包含本机绝对路径，请改用仓库相对路径"))
        # 标题里的行内代码仍参与锚点命名（如 `make new-module`）。
        visible = list(prose(lines))
        anchors[name] = headings(visible)
        docs[name] = [(n, re.sub(r"(`+)(.+?)\1", "", line)) for n, line in visible]

    counts = {}
    for name, lines in docs.items():
        definitions = {m[1].casefold() for _, line in lines if (m := DEFINITION.match(line))}
        for number, line in lines:
            for label, ref in REFERENCE.findall(line):
                if (ref or label).casefold() not in definitions:
                    errors.append((name, number, f"引用未定义：{ref or label}"))
            for angled, plain in LINK.findall(line):
                raw = angled or plain
                try:
                    url = urlsplit(raw)
                except ValueError:
                    errors.append((name, number, "链接格式无效"))
                    continue
                if url.scheme or url.netloc:
                    continue  # 不联网探测外链
                path, fragment = unquote(url.path), unquote(url.fragment)
                target = posixpath.normpath(posixpath.join(posixpath.dirname(name), path)) if path else name
                issue = None
                if path.startswith(("/", "~/", "\\")) or LOCAL_PATH.match(path) or target.split("/")[0] == "..":
                    issue = "链接必须在仓库内使用相对路径"
                elif target not in paths and target not in dirs:
                    issue = "目标不存在或大小写不匹配"
                elif name not in untracked and target in untracked:
                    issue = "已跟踪文档引用了未跟踪文件，请将目标一并加入 Git"
                elif fragment and target in anchors and fragment not in anchors[target]:
                    issue = "标题锚点不存在"
                elif fragment and target in paths and target not in anchors and fragment.startswith("L"):
                    match = LINE_ANCHOR.fullmatch(fragment)
                    if target not in counts:
                        with (root / target).open("rb") as src:
                            counts[target] = sum(1 for _ in src)
                    if not match or not 1 <= int(match[1]) <= int(match[2] or match[1]) <= counts[target]:
                        issue = "源码行号无效或越界"
                if issue and not LOCAL_PATH.search(raw):
                    errors.append((name, number, f"{issue}：{raw}"))
    return errors


def main():
    listing = subprocess.check_output(
        ["git", "ls-files", "-z", "-t", "--cached", "--others", "--exclude-standard"], cwd=ROOT
    )
    # -t 用 “? ” 标记未跟踪文件：本地仍检查草稿，但不能让它掩盖提交中的断链。
    files, untracked = set(), set()
    for entry in listing.decode().split("\0"):
        if not entry:
            continue
        tag, path = entry.split(" ", 1)
        if not (ROOT / path).is_symlink() and (ROOT / path).is_file():
            files.add(path)
            if tag == "?":
                untracked.add(path)
    errors = check(ROOT, files, untracked)
    for name, line, message in errors:
        print(f"{name}:{line}: {message}", file=sys.stderr)
    print(f"文档检查：{sum(map(markdown, files))} 份 Markdown，{len(errors)} 个问题")
    return int(bool(errors))


if __name__ == "__main__":
    sys.exit(main())
