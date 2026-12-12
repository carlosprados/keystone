#!/usr/bin/env python3
"""Merge govulncheck's per-binary SARIF into one report GitHub code scanning accepts.

    vulnsarif.py go.mod keystone=keystone.sarif keystonectl=... > govulncheck.sarif

govulncheck in binary mode writes results without a file location, which code
scanning rejects, and it reports modules no code calls alongside the ones it
does. This keeps only what a binary can reach (level "error", the findings that
fail scripts/vulncheck.sh), merges the three binaries into one run with one
result per advisory, and anchors each result on the go.mod line that picks the
version: the module's require line, or the toolchain line for the standard
library. Moving that line is the fix, so that is where the alert points.
"""

import json
import re
import sys


def gomod_line(lines, module):
    if module == "stdlib":
        pattern = r"^toolchain\s"
    else:
        pattern = r"^\s*(?:require\s+)?" + re.escape(module) + r"\s"
    for n, line in enumerate(lines, 1):
        if re.match(pattern, line):
            return n
    return 1


def modules_of(result):
    found = set()
    for flow in result.get("codeFlows", []):
        for thread in flow["threadFlows"]:
            for loc in thread["locations"]:
                if "module" in loc:
                    found.add(loc["module"].split("@")[0])
    return found


def main(gomod, inputs):
    lines = open(gomod).read().splitlines()
    rules, merged, driver = {}, {}, None
    for spec in inputs:
        binary, path = spec.split("=", 1)
        run = json.load(open(path))["runs"][0]
        driver = driver or run["tool"]["driver"]
        known = {r["id"]: r for r in run["tool"]["driver"].get("rules", [])}
        for res in run.get("results", []):
            if res.get("level") != "error":
                continue
            rule = res["ruleId"]
            rules[rule] = known[rule]
            entry = merged.setdefault(rule, {"res": res, "binaries": [], "modules": set()})
            entry["binaries"].append(binary)
            entry["modules"] |= modules_of(res)

    results = []
    for rule, entry in sorted(merged.items()):
        module = sorted(entry["modules"])[0] if entry["modules"] else "stdlib"
        results.append({
            "ruleId": rule,
            "level": "error",
            "message": {"text": "%s Reachable in: %s." % (
                entry["res"]["message"]["text"], ", ".join(entry["binaries"]))},
            "locations": [{"physicalLocation": {
                "artifactLocation": {"uri": "go.mod"},
                "region": {"startLine": gomod_line(lines, module)},
            }}],
        })

    tool = {"driver": {k: v for k, v in (driver or {"name": "govulncheck"}).items() if k != "rules"}}
    tool["driver"]["rules"] = [rules[r] for r in sorted(rules)]
    json.dump({
        "$schema": "https://json.schemastore.org/sarif-2.1.0.json",
        "version": "2.1.0",
        "runs": [{"tool": tool, "results": results}],
    }, sys.stdout, indent=1)


if __name__ == "__main__":
    if len(sys.argv) < 3:
        sys.exit(__doc__)
    main(sys.argv[1], sys.argv[2:])
