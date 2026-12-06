#!/usr/bin/env python3
"""Regenerate the test inventory (docs/TESTS.md + docs/tests.tsv) from the Go suite.

What it does:
  - Scans internal/app/*_test.go for `func TestXxx(t *testing.T)` (TestMain excluded).
  - Groups each test by feature area via FILE_AREA below.
  - Preserves the human-written "What it verifies" text for tests already documented
    in docs/tests.tsv; new tests get a "TODO: describe" placeholder.
  - Reports drift: tests added (need a description) and tests removed (dropped).

The one-line descriptions are written by a human/LLM, not by this script — it only
keeps the skeleton in sync with the code so the list never silently drifts.

Usage:
  python3 scripts/gen_test_docs.py          # regenerate both files, print a drift report
  python3 scripts/gen_test_docs.py --check   # exit 1 if any test is undocumented or stale (CI)
"""
import re
import sys
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
TEST_DIR = REPO / "internal" / "app"
MD_PATH = REPO / "docs" / "TESTS.md"
TSV_PATH = REPO / "docs" / "tests.tsv"
TODO = "TODO: describe"
TYPE = "Automated (Go unit test)"

# Ordered feature areas; also the display order in both outputs.
FILE_AREA = [
    ("seed_test.go", "Cookie & proxy seeding"),
    ("cookie_guard_test.go", "Cookie auth guard"),
    ("cookie_refresh_test.go", "Cookie refresh"),
    ("cookie_parse_test.go", "Cookie parsing"),
    ("authuser_test.go", "Multi-account (authuser)"),
    ("rotate_test.go", "Cookie rotation & keep-alive"),
    ("gemini_test.go", "Upstream Gemini protocol"),
    ("gemini_api_test.go", "Native Gemini API (/v1beta)"),
    ("webchannel_test.go", "WebChannel transport"),
    ("bl_test.go", "bl version auto-fetch"),
    ("hydrogen_test.go", "Hydrogen model mapping"),
    ("client_test.go", "HTTP client & fingerprint"),
    ("client_timeout_test.go", "Client timeout"),
    ("timeout_retry_test.go", "Timeout retry"),
    ("keepalive_test.go", "Stream keep-alive"),
    ("upload_probe_test.go", "Upload probe"),
    ("toolgate_test.go", "Tool gating"),
    ("strict_model_test.go", "Strict model validation"),
    ("video_input_test.go", "Video input handling"),
    ("video_cooldown_test.go", "Video quota cooldown"),
    ("video_quota_test.go", "Video quota"),
    ("video_pick_test.go", "Video account selection"),
    ("video_ack_test.go", "Video accept/ack"),
    ("image_upscale_test.go", "Image upscale"),
    ("mcp_media_test.go", "MCP media tools"),
    ("prompt_limit_test.go", "Prompt length limit"),
    ("messages_test.go", "Message formatting"),
    ("clientinfo_test.go", "Caller traffic logging"),
    ("proxy_env_test.go", "Proxy env-var credentials"),
    ("proxy_exhaustion_test.go", "Proxy pool exhaustion"),
    ("temporary_chat_test.go", "Temporary chat"),
    ("search_test.go", "Web search"),
    ("apikey_test.go", "API key auth"),
    ("ui_markup_test.go", "Admin UI markup"),
]
AREA_OF = dict(FILE_AREA)
AREA_RANK = {fn: i for i, (fn, _) in enumerate(FILE_AREA)}

FUNC_RE = re.compile(r"^func (Test\w+)\s*\(", re.MULTILINE)


def discover():
    """Return rows [(area, test, file)] in display order."""
    rows = []
    for path in sorted(TEST_DIR.glob("*_test.go")):
        fn = path.name
        src = path.read_text(encoding="utf-8")
        for test in FUNC_RE.findall(src):
            if test == "TestMain":
                continue
            area = AREA_OF.get(fn, "Other")
            rows.append((area, test, fn))
    # Sort by area rank (Other last), then file, then keep source order via a stable index.
    rows.sort(key=lambda r: (AREA_RANK.get(r[2], len(FILE_AREA)), r[2]))
    return rows


def load_existing_descriptions():
    """Map test name -> prior description from docs/tests.tsv, if any."""
    if not TSV_PATH.exists():
        return {}
    desc = {}
    for i, line in enumerate(TSV_PATH.read_text(encoding="utf-8").splitlines()):
        if i == 0 or not line.strip():
            continue
        cols = line.split("\t")
        if len(cols) >= 6:
            desc[cols[2]] = cols[5]
    return desc


def main():
    check = "--check" in sys.argv[1:]
    rows = discover()
    prior = load_existing_descriptions()

    current_names = {t for _, t, _ in rows}
    added = [t for _, t, _ in rows if t not in prior]
    removed = sorted(set(prior) - current_names)

    # Build enriched rows with descriptions.
    enriched = []
    for idx, (area, test, fn) in enumerate(rows, start=1):
        enriched.append((idx, area, test, fn, TYPE, prior.get(test, TODO)))

    todos = [t for _, _, t, _, _, d in enriched if d == TODO]

    if check:
        problems = []
        if added:
            problems.append(f"{len(added)} undocumented test(s): {', '.join(added)}")
        if removed:
            problems.append(f"{len(removed)} removed test(s) still in docs: {', '.join(removed)}")
        if todos:
            problems.append(f"{len(todos)} test(s) with a TODO description: {', '.join(todos)}")
        if problems:
            print("test-docs drift detected:\n  - " + "\n  - ".join(problems), file=sys.stderr)
            print("Run: python3 scripts/gen_test_docs.py, then fill in any TODO rows.", file=sys.stderr)
            return 1
        print(f"test-docs up to date: {len(enriched)} tests, all documented.")
        return 0

    # Write TSV.
    TSV_PATH.parent.mkdir(parents=True, exist_ok=True)
    tsv = ["\t".join(["ID", "Area", "Test", "File", "Type", "What it verifies"])]
    for idx, area, test, fn, typ, desc in enriched:
        tsv.append("\t".join([str(idx), area, test, fn, typ, desc]))
    TSV_PATH.write_text("\n".join(tsv) + "\n", encoding="utf-8")

    # Write Markdown, grouped by area in display order.
    md = ["# Test documentation", "",
          "Generated from the Go test suite (`internal/app/*_test.go`) by "
          "`scripts/gen_test_docs.py`; regeneratable.", "",
          f"Total tests: {len(enriched)}", ""]
    seen_area = []
    for _, (fn, area) in enumerate(FILE_AREA):
        if area not in seen_area:
            seen_area.append(area)
    if any(a == "Other" for _, a, _, _, _, _ in enriched):
        seen_area.append("Other")
    for area in seen_area:
        area_rows = [r for r in enriched if r[1] == area]
        if not area_rows:
            continue
        md += [f"## {area}", "", "| # | Test | File | What it verifies |", "|---|---|---|---|"]
        for idx, _, test, fn, _, desc in area_rows:
            md.append(f"| {idx} | {test} | {fn} | {desc} |")
        md.append("")
    MD_PATH.write_text("\n".join(md), encoding="utf-8")

    print(f"Wrote {TSV_PATH.relative_to(REPO)} and {MD_PATH.relative_to(REPO)}: "
          f"{len(enriched)} tests.")
    if added:
        print(f"  NEW ({len(added)}, need a description): {', '.join(added)}")
    if removed:
        print(f"  REMOVED ({len(removed)}, dropped from docs): {', '.join(removed)}")
    if todos:
        print(f"  {len(todos)} row(s) still marked '{TODO}' — fill these in.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
