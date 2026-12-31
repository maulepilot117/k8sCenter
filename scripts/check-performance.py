"""Check allocation budgets in go test -benchmem output. Timing is informational."""
import os
import re
import sys

# Keep some headroom for platform, coverage and toolchain differences.
BUDGETS = {"PodPage": (650_000, 5600), "MaskPayload": (4096, 25)}
seen = set()
for line in sys.stdin:
    print(line, end="")
    match = re.match(r"Benchmark(\w+)(?:-\d+)?\s+", line)
    if not match or match[1] not in BUDGETS:
        continue
    name = match[1]
    fields = line.split()
    values = (int(fields[fields.index("B/op") - 1]), int(fields[fields.index("allocs/op") - 1]))
    if any(n > limit for n, limit in zip(values, BUDGETS[name])):
        sys.exit(f"{name} exceeded byte or allocation budget {BUDGETS[name]} with {values}")
    if summary := os.getenv("GITHUB_STEP_SUMMARY"):
        nanos = float(fields[fields.index("ns/op") - 1])
        with open(summary, "a", encoding="utf-8") as out:
            print(f"- {name} on {os.uname().machine} • {nanos:g} ns/op • {values[0]} B/op • {values[1]} allocs/op", file=out)
    seen.add(name)
if seen != set(BUDGETS):
    sys.exit(f"Missing benchmark results for {sorted(set(BUDGETS) - seen)}")
