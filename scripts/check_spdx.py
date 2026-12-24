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
  SPDX line.

Covered: source code (see COMMENT). Not covered: SQL migrations, YAML, Helm
templates, Markdown, JSON, CSS and HTML.

    python3 scripts/check_spdx.py    # from the repository root
"""

import fnmatch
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

# how far into a file the header and the credits are looked for
HEAD_LINES = 10
KINDS = ("generated", "third-party", "adapted")


@dataclass(frozen=True)
class Exception_:
    pattern: str
    kind: str
    credit: str


def parse_exceptions(text):
    """`<path or glob> <kind> [credit text]` per line; `#` starts a comment."""
    out = []
    for n, line in enumerate(text.splitlines(), 1):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        parts = line.split(None, 2)
        if len(parts) < 2 or parts[1] not in KINDS:
            raise ValueError(f".spdx-exceptions:{n}: <path> {'|'.join(KINDS)} [credit]")
        credit = parts[2] if len(parts) == 3 else ""
        if parts[1] != "generated" and not credit:
            raise ValueError(f".spdx-exceptions:{n}: {parts[1]} needs the credit it keeps")
        out.append(Exception_(parts[0], parts[1], credit))
    return out


def head(text):
    lines = text.splitlines()
    if lines and lines[0].startswith("#!"):
        lines = lines[1:]
    return lines[:HEAD_LINES]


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
        lines = head(read(path))
        q = re.escape(c)
        if rule:
            if not any(rule.credit in line for line in lines):
                problems.append(f"{path}: lost its credit {rule.credit!r}")
            if rule.kind == "adapted" and not any(
                re.match(rf"{q} SPDX-License-Identifier: \S", line) for line in lines
            ):
                problems.append(f"{path}: adapted, but has no SPDX-License-Identifier line")
            continue
        copyright = any(re.match(rf"{q} Copyright \d{{4}}(-\d{{4}})? FuseOne\b", l) for l in lines)
        spdx = any(re.fullmatch(rf"{q} SPDX-License-Identifier: Apache-2\.0\s*", l) for l in lines)
        if not (copyright and spdx):
            missing = [w for w, ok in (("Copyright FuseOne", copyright), ("SPDX", spdx)) if not ok]
            problems.append(
                f"{path}: no {' or '.join(missing)} line in its first {HEAD_LINES} "
                f"({c} Copyright 2026 FuseOne / {c} SPDX-License-Identifier: Apache-2.0)"
            )
    for e in exceptions:
        if e not in used:
            problems.append(f".spdx-exceptions: {e.pattern} matches no file")
    return problems


def main():
    root = Path(subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True).strip())
    paths = subprocess.check_output(["git", "ls-files"], cwd=root, text=True).splitlines()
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
