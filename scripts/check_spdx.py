#!/usr/bin/env python3
# Copyright 2026 FuseOne
# SPDX-License-Identifier: Apache-2.0

"""Checks the license header of every source file git tracks.

Our own files open (after a shebang) with two comment lines, in the
language's comment style:

    // Copyright 2026 FuseOne
    // SPDX-License-Identifier: Apache-2.0

The files in .spdx-exceptions are the others:
- generated ones are skipped;
- third-party ones must keep their own credit;
- adapted ones must keep their credit and still name their license with an
  SPDX line matching the expression in the list.

Covered: source code (see COMMENT). Not covered: SQL migrations, YAML, Helm
templates, Markdown, JSON, CSS and HTML.

    python3 scripts/check_spdx.py    # from the repository root
"""

import fnmatch
import os
import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

# the comment that opens a header line, by extension
COMMENT = {
    ".rs": "//", ".go": "//", ".ts": "//", ".tsx": "//", ".js": "//",
    ".mjs": "//", ".cjs": "//", ".proto": "//",
    ".py": "#", ".sh": "#", ".rego": "#",
    ".lua": "--",
}

# Required credits and adapted SPDX declarations must appear in these first lines.
HEAD_LINES = 10
KINDS = ("generated", "third-party", "adapted")


@dataclass(frozen=True)
class Exception_:
    pattern: str
    kind: str
    credit: str
    spdx: str = ""


def parse_exceptions(text):
    """Read the rules in .spdx-exceptions, skipping comments and blank lines."""
    out = []
    for n, line in enumerate(text.splitlines(), 1):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        parts = line.split(None, 2)
        if len(parts) < 2 or parts[1] not in KINDS:
            raise ValueError(f".spdx-exceptions:{n}: <path> {'|'.join(KINDS)} [credit]")
        credit = parts[2] if len(parts) == 3 else ""
        spdx = ""
        if parts[1] == "adapted":
            expression, _, credit = credit.partition("|")
            spdx, credit = expression.strip(), credit.strip()
            if not spdx or not credit:
                raise ValueError(f".spdx-exceptions:{n}: expected adapted <SPDX> | <credit>")
        if parts[1] != "generated" and not credit:
            raise ValueError(f".spdx-exceptions:{n}: {parts[1]} needs the credit it keeps")
        out.append(Exception_(parts[0], parts[1], credit, spdx))
    return out


def header(text, comment):
    """Opening comments and blank lines, preserving positions after any shebang."""
    lines = text.splitlines()
    # A Rust inner attribute such as #![allow(dead_code)] is code.
    if lines and re.match(r"^#![ \t]*/", lines[0]):
        lines = lines[1:]
    for i, line in enumerate(lines):
        if line.strip() and not line.lstrip().startswith(comment):
            return lines[:i]
    return lines


def check(paths, read, exceptions):
    """The problems of the files `paths` (read by `read(path)`), one line each."""
    problems = []
    used = set()
    for path in paths:
        c = COMMENT.get(Path(path).suffix)
        if c is None:
            continue
        rule = next((e for e in exceptions if fnmatch.fnmatch(path, e.pattern)), None)
        if rule:
            used.add(rule)
        if rule and rule.kind == "generated":
            continue
        lines = header(read(path), c)
        q = re.escape(c)
        if rule:
            if not any(rule.credit in line for line in lines[:HEAD_LINES]):
                problems.append(f"{path}: lost its credit {rule.credit!r}")
            if rule.kind == "adapted":
                # A second declaration can occur later in a long opening comment.
                ids = [i for i, line in enumerate(lines)
                       if re.match(rf"\s*{q}\s*SPDX-License-Identifier:", line)]
                if (len(ids) != 1 or ids[0] >= HEAD_LINES
                        or lines[ids[0]].rstrip() != f"{c} SPDX-License-Identifier: {rule.spdx}"):
                    problems.append(f"{path}: expected SPDX-License-Identifier: {rule.spdx}")
            continue
        if (len(lines) < 2
                or not re.fullmatch(rf"{q} Copyright \d{{4}}(-\d{{4}})? FuseOne\s*", lines[0])
                or lines[1].rstrip() != f"{c} SPDX-License-Identifier: Apache-2.0"):
            problems.append(
                f"{path}: expected two opening lines after any shebang "
                f"({c} Copyright 2026 FuseOne / {c} SPDX-License-Identifier: Apache-2.0)"
            )
        elif any(re.match(rf"\s*{q}\s*SPDX-License-Identifier:", line) for line in lines[2:]):
            problems.append(f"{path}: multiple SPDX-License-Identifier lines in the header")
    for e in exceptions:
        if e not in used:
            problems.append(f".spdx-exceptions: {e.pattern} matches no file")
    return problems


def main():
    root = Path(subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True).strip())
    # Git otherwise quotes some paths, including names with non-ASCII characters.
    tracked = subprocess.check_output(["git", "ls-files", "-z"], cwd=root)
    paths = (os.fsdecode(p) for p in tracked.split(b"\0") if p)
    exceptions = parse_exceptions((root / ".spdx-exceptions").read_text())
    read = lambda p: (root / p).read_text(errors="replace")
    problems = check([p for p in paths if (root / p).is_file()], read, exceptions)
    for p in problems:
        print(p)
    if problems:
        print(f"\n{len(problems)} problem(s). Own files: add the two header lines. "
              "Others: list them in .spdx-exceptions with the credit they keep.")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
