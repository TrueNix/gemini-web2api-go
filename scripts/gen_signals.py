#!/usr/bin/env python3
"""Sync docs/SIGNALS.md -> the 'Signals' tab of the RT testing Google Sheet.

docs/SIGNALS.md is the source of truth. This script parses its per-category
Markdown tables and overwrites the Signals tab (title + header + rows), so you
edit signals in one place (the repo) and push them to the sheet.

Env:
  SIGNALS_SHEET_ID              spreadsheet id (kept out of git; see .env.example)
  GOOGLE_APPLICATION_CREDENTIALS service-account key with Editor on the sheet

Usage:
  python3 scripts/gen_signals.py              # parse SIGNALS.md and sync to the sheet
  python3 scripts/gen_signals.py --dry-run     # parse only: print counts + rows, no network
"""
import os
import re
import sys
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
MD_PATH = REPO / "docs" / "SIGNALS.md"
# The tab was renamed in the sheet; a stale name makes the sync create a duplicate tab.
TAB = os.environ.get("SIGNALS_TAB", "Signals (Gemini-Web2API-GO)")
HEADER = ["Category", "Signal", "Source / where captured", "What it tells you", "Notes"]
GREEN_HDR = {"red": 0.62, "green": 0.84, "blue": 0.62}


def clean(cell: str) -> str:
    """Strip Markdown decoration and normalize punctuation for a plain sheet cell."""
    s = cell.strip()
    s = s.replace("`", "").replace("**", "")
    s = s.replace("→", "->").replace("≈", "~")
    s = s.replace("–", "-").replace("—", "-")  # en/em dash
    return s.strip()


def parse(md: str):
    """Return [[Category, Signal, Source, What, Notes], ...] from the MD tables."""
    rows = []
    category = None
    for line in md.splitlines():
        if line.startswith("## "):          # category heading (not the top-level '# ')
            category = line[3:].strip()
            continue
        if not line.lstrip().startswith("|"):
            continue
        cells = [c.strip() for c in line.strip().strip("|").split("|")]
        if len(cells) < 4:
            continue
        if set("".join(cells)) <= set("-: "):     # separator row |---|---|
            continue
        if cells[0].strip().lower() == "signal":   # table header row
            continue
        signal, source, what, notes = (clean(c) for c in cells[:4])
        rows.append([category or "", signal, source, what, notes])
    return rows


def main():
    if not MD_PATH.exists():
        sys.exit(f"missing {MD_PATH}")
    rows = parse(MD_PATH.read_text(encoding="utf-8"))
    cats = []
    for r in rows:
        if r[0] not in cats:
            cats.append(r[0])
    print(f"parsed {len(rows)} signals across {len(cats)} categories:")
    for c in cats:
        print(f"  - {c}: {sum(1 for r in rows if r[0] == c)}")

    if "--dry-run" in sys.argv[1:]:
        print("\n(dry run: first 3 rows)")
        for r in rows[:3]:
            print("   ", r)
        return 0

    env = REPO / ".env"  # same convention as the export scripts: .env fills unset vars
    if env.exists():
        for line in env.read_text().splitlines():
            line = line.strip()
            if "=" in line and not line.startswith("#"):
                k, _, v = line.partition("=")
                os.environ.setdefault(k.strip(), v.strip())
    sheet_id = os.environ.get("SIGNALS_SHEET_ID")
    if not sheet_id:
        sys.exit("SIGNALS_SHEET_ID not set (add it to .env; see .env.example)")
    key = os.environ.get("GOOGLE_APPLICATION_CREDENTIALS")
    if not key or not os.path.isfile(key):
        sys.exit(f"GOOGLE_APPLICATION_CREDENTIALS not usable: {key!r}")

    from google.oauth2 import service_account
    from googleapiclient.discovery import build

    creds = service_account.Credentials.from_service_account_file(
        key, scopes=["https://www.googleapis.com/auth/spreadsheets"]
    )
    ss = build("sheets", "v4", credentials=creds, cache_discovery=False).spreadsheets()

    meta = ss.get(spreadsheetId=sheet_id).execute()
    sheets = {s["properties"]["title"]: s["properties"]["sheetId"] for s in meta["sheets"]}
    if TAB not in sheets:
        resp = ss.batchUpdate(spreadsheetId=sheet_id, body={"requests": [
            {"addSheet": {"properties": {"title": TAB}}}
        ]}).execute()
        gid = resp["replies"][0]["addSheet"]["properties"]["sheetId"]
        print(f"created tab '{TAB}'")
    else:
        gid = sheets[TAB]

    title = [[f"Signals extractable from Gemini-Web2API-GO. Source of truth: "
              f"docs/SIGNALS.md (synced by scripts/gen_signals.py). {len(rows)} signals."]]
    ss.values().clear(spreadsheetId=sheet_id, range=f"'{TAB}'!A1:Z500").execute()
    ss.values().update(
        spreadsheetId=sheet_id, range=f"'{TAB}'!A1", valueInputOption="RAW",
        body={"values": title + [HEADER] + rows},
    ).execute()
    ss.batchUpdate(spreadsheetId=sheet_id, body={"requests": [
        {"repeatCell": {
            "range": {"sheetId": gid, "startRowIndex": 1, "endRowIndex": 2,
                      "startColumnIndex": 0, "endColumnIndex": 5},
            "cell": {"userEnteredFormat": {"backgroundColor": GREEN_HDR,
                                           "textFormat": {"bold": True}}},
            "fields": "userEnteredFormat(backgroundColor,textFormat)"}},
        {"updateSheetProperties": {
            "properties": {"sheetId": gid, "gridProperties": {"frozenRowCount": 2}},
            "fields": "gridProperties.frozenRowCount"}},
    ]}).execute()
    print(f"synced {len(rows)} signals to the '{TAB}' tab")
    return 0


if __name__ == "__main__":
    sys.exit(main())
