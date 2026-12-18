#!/usr/bin/env python3
"""Lint the specs in specs/*.md.

- Every rule is defined once: a rule definition is a list item that starts with its bold ID (`- **CTP-12** ...`).
- Every rule ID mentioned anywhere in the specs, the conformance suite or the implementations exists
  (`C-63`, `CTP-T4`, `DSCS-5.4` -> rule DSCS-5).
- Every spec file that the specs link to (`foo.md`) exists.

Usage: hack/check-specs.py"""
import glob, os, re, sys

root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
specs = sorted(glob.glob(os.path.join(root, "specs", "*.md")))
# IDs: PREFIX-N, PREFIX-Na, and PREFIX-LN (CTP-T4: rule 4 of CTP's template section T).
ID = r"[A-Z]+-(?:[A-Z]+-)?(?:[A-Z])?[0-9]+[a-z]?"
DEF = re.compile(r"^\s*[-*] \*\*(" + ID + r")\*\*")
errors = []
defined = {}
for path in specs:
    for n, line in enumerate(open(path, encoding="utf-8"), 1):
        m = DEF.match(line)
        if m:
            rid = m.group(1)
            where = f"{os.path.relpath(path, root)}:{n}"
            if rid in defined:
                errors.append(f"{where}: {rid} is already defined at {defined[rid]}")
            else:
                defined[rid] = where

prefixes = sorted({re.match(r"(.*?-(?:[A-Z]+-)?[A-Z]?)[0-9]+[a-z]?$", r).group(1) for r in defined}, key=len, reverse=True)
REF = re.compile(r"(?<![A-Za-z0-9_-])(" + "|".join(map(re.escape, prefixes)) + r")([0-9]+[a-z]?)(?:\.[0-9]+)*(?![A-Za-z0-9_])")
files = specs + [p for pat in ("conformance/**/*.go", "implementations/go/**/*.go", "implementations/rust/crates/**/*.rs",
                               "implementations/*/*.md")
                 for p in glob.glob(os.path.join(root, pat), recursive=True)]
for path in files:
    rel = os.path.relpath(path, root)
    for n, line in enumerate(open(path, encoding="utf-8", errors="replace"), 1):
        for m in REF.finditer(line):
            rid = m.group(1) + m.group(2)
            if rid not in defined:
                errors.append(f"{rel}:{n}: unknown rule {rid}")
        if rel.startswith("specs/"):
            for link in re.findall(r"`([a-z0-9-]+\.md)`", line):
                if not os.path.exists(os.path.join(root, "specs", link)) and link not in ("README.md", "AGENTS.md"):
                    errors.append(f"{rel}:{n}: unknown spec file {link}")

for e in errors:
    print(e, file=sys.stderr)
print(f"{len(defined)} rules in {len(specs)} spec files; {len(errors)} problems")
sys.exit(1 if errors else 0)
