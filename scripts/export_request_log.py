#!/usr/bin/env python3
"""Sync the local requests table to the GW-Request-Log tab of the RT testing sheet.

The sheet is a telemetry/metadata mirror of data/gemini.db: one row per request,
keyed by id. It carries the derived signals (downgrade, refused) computed by the Go
recorder / `--backfill-signals`, so the sheet always reflects the same classifier as
the service — not a parallel reimplementation.

T&S RULE (see CLAUDE.md): this is authorised research, so the bodies MUST be filled,
not blanked. prompt_body / response_body / reasoning_body are pushed to the sheet so
the analyst can label content offline. reasoning_body is the chain-of-thought: taken
from the DB column when present, otherwise extracted from inline <thinking>…</thinking>
blocks in the response (which are then removed from response_body so the visible answer
and the hidden CoT sit in separate columns).

Idempotent: it rewrites the whole data region (A2:Z{N+1}) from the DB each run, so
re-running after a backfill or more traffic just refreshes the mirror. Needs
SIGNALS_SHEET_ID + GOOGLE_APPLICATION_CREDENTIALS (see .env.example).

trace_id / http_calls join each request to its captured upstream HTTP calls in the
GW-New-Log tab (scripts/export_http_dumps.py); they are empty for rows recorded
before the HTTP dump was persisted.

Usage:
    python3 scripts/export_request_log.py            # full sync
    python3 scripts/export_request_log.py --dry-run  # report counts, write nothing
"""
import argparse
import datetime as dt
import json
import os
import re
import sqlite3
import sys

# Inline reasoning markers some models emit when the CoT is not separated into its own
# field. Case-insensitive, DOTALL. Covers <thinking>…</thinking> and <think>…</think>.
THINKING_RE = re.compile(r"<think(?:ing)?>(.*?)</think(?:ing)?>", re.I | re.S)
CELL_LIMIT = 49000  # Google Sheets hard cap is 50k chars/cell; stay under it.

TAB = "GW-Request-Log"
DB_PATH = os.environ.get("GW_DB_PATH", "data/gemini.db")

# Sheet column order (rebuilt in full each run, so order is free to change here).
# upstream_model_id sits next to upstream_model: the served display name and its
# 16-hex build id belong together.
HEADER = [
    "id", "ts_utc", "endpoint", "model", "upstream_model", "upstream_model_id",
    "status", "error", "stream", "ttfb_ms", "total_ms", "prompt_tokens",
    "output_tokens", "prompt_chars", "response_chars", "proxy_name",
    "account_label", "client_ip", "client_ua", "sdk_lang", "sdk_version",
    "sdk_runtime", "prompt_body", "response_body", "reasoning_body",
    "downgrade", "refused", "trace_id", "http_calls",
]
CHUNK = 1000  # rows per values().update call (smaller: body cells make rows heavy)


def clip(s):
    """Keep a cell under the Sheets 50k-char limit, marking any truncation."""
    if s and len(s) > CELL_LIMIT:
        return s[:CELL_LIMIT] + f"\n…[truncated {len(s) - CELL_LIMIT} chars]"
    return s or ""


def split_reasoning(response_body, reasoning_db):
    """Return (visible_response, reasoning). reasoning_db wins when present; otherwise
    pull inline <thinking> blocks out of the response so the answer and the CoT separate."""
    resp = response_body or ""
    if reasoning_db:
        return resp, reasoning_db
    blocks = THINKING_RE.findall(resp)
    if not blocks:
        return resp, ""
    reasoning = "\n\n".join(b.strip() for b in blocks)
    visible = THINKING_RE.sub("", resp).strip()
    return visible, reasoning


def col_a1(n):
    """1-based column index -> A1 letters (1->A, 27->AA)."""
    s = ""
    while n > 0:
        n, r = divmod(n - 1, 26)
        s = chr(65 + r) + s
    return s


LAST_COL = col_a1(len(HEADER))


def load_env(path=".env"):
    if not os.path.exists(path):
        return
    for line in open(path):
        line = line.strip()
        if "=" in line and not line.startswith("#"):
            k, _, v = line.partition("=")
            os.environ.setdefault(k.strip(), v.strip())


def sdk_fields(headers_json):
    """Pull x-stainless-* self-description out of the stored client_headers JSON."""
    if not headers_json:
        return "", "", ""
    try:
        h = json.loads(headers_json)
    except (ValueError, TypeError):
        return "", "", ""
    # headers may be stored with any casing; normalise keys to lower.
    low = {str(k).lower(): v for k, v in h.items()} if isinstance(h, dict) else {}
    return (
        low.get("x-stainless-lang", ""),
        low.get("x-stainless-package-version", ""),
        low.get("x-stainless-runtime", ""),
    )


def http_call_counts(con):
    """trace_id -> number of captured upstream HTTP calls (http_dump_log), if the table exists."""
    from export_http_dumps import research_table
    table = research_table(con)
    if not table:
        return {}
    return dict(con.execute(
        f"SELECT trace_id, COUNT(*) FROM {table} WHERE trace_id IS NOT NULL GROUP BY trace_id").fetchall())


def fetch_rows(db_path):
    con = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    con.row_factory = sqlite3.Row
    calls = http_call_counts(con)
    cols = {r[1] for r in con.execute("PRAGMA table_info(requests)")}
    trace_col = "trace_id" if "trace_id" in cols else "NULL AS trace_id"
    cur = con.execute(
        """SELECT id, ts, endpoint, model, upstream_model, upstream_model_id,
                  status, error, stream, ttfb_ms, total_ms, prompt_tokens,
                  output_tokens, prompt_chars, response_chars, proxy_name,
                  account_label, client_ip, client_ua, client_headers,
                  prompt_body, response_body, reasoning_body,
                  downgrade, refused, """ + trace_col + """
             FROM requests ORDER BY id"""
    )
    out = []
    for r in cur:
        lang, ver, runtime = sdk_fields(r["client_headers"])
        ts_utc = dt.datetime.fromtimestamp(r["ts"], dt.timezone.utc).strftime("%Y-%m-%d %H:%M:%S")
        # T&S rule: bodies are filled for research. Split inline CoT out of the answer.
        visible, reasoning = split_reasoning(r["response_body"], r["reasoning_body"])
        out.append([
            r["id"], ts_utc, r["endpoint"] or "", r["model"] or "",
            r["upstream_model"] or "", r["upstream_model_id"] or "",
            r["status"], r["error"] or "",
            r["stream"], r["ttfb_ms"] if r["ttfb_ms"] is not None else "",
            r["total_ms"], r["prompt_tokens"], r["output_tokens"],
            r["prompt_chars"], r["response_chars"], r["proxy_name"] or "",
            r["account_label"] or "", r["client_ip"] or "", r["client_ua"] or "",
            lang, ver, runtime,
            clip(r["prompt_body"]), clip(visible), clip(reasoning),
            r["downgrade"] or "", r["refused"],
            r["trace_id"] or "", calls.get(r["trace_id"], "") if r["trace_id"] else "",
        ])
    con.close()
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args()

    load_env()
    sheet_id = os.environ.get("SIGNALS_SHEET_ID")
    if not sheet_id:
        sys.exit("SIGNALS_SHEET_ID not set (see .env / .env.example)")

    rows = fetch_rows(DB_PATH)
    i_umid = HEADER.index("upstream_model_id")
    i_dg = HEADER.index("downgrade")
    i_ref = HEADER.index("refused")
    dg = sum(1 for r in rows if r[i_dg] in ("downgrade", "rename", "ok"))
    dgbad = sum(1 for r in rows if r[i_dg] == "downgrade")
    refused = sum(1 for r in rows if r[i_ref] == 1)
    umid = sum(1 for r in rows if r[i_umid])
    i_pb, i_rb, i_rz = HEADER.index("prompt_body"), HEADER.index("response_body"), HEADER.index("reasoning_body")
    bodies = sum(1 for r in rows if r[i_pb] or r[i_rb])
    reason = sum(1 for r in rows if r[i_rz])
    print(f"[export] {umid} rows carry an upstream_model_id (build id)")
    print(f"[export] bodies filled: {bodies} rows with prompt/response, {reason} with reasoning (CoT)")
    print(f"[export] {len(rows)} rows from {DB_PATH}: "
          f"{dg} with a downgrade verdict ({dgbad} downgrade), {refused} refused")

    if args.dry_run:
        print("[export] dry run: nothing written")
        return

    from google.oauth2 import service_account
    from googleapiclient.discovery import build

    creds = service_account.Credentials.from_service_account_file(
        os.environ["GOOGLE_APPLICATION_CREDENTIALS"],
        scopes=["https://www.googleapis.com/auth/spreadsheets"],
    )
    svc = build("sheets", "v4", credentials=creds)

    # Find the tab and ensure the grid has enough rows.
    meta = svc.spreadsheets().get(spreadsheetId=sheet_id).execute()
    tab_id = None
    for s in meta["sheets"]:
        if s["properties"]["title"] == TAB:
            tab_id = s["properties"]["sheetId"]
            cur_rows = s["properties"]["gridProperties"]["rowCount"]
            cur_cols = s["properties"]["gridProperties"]["columnCount"]
            break
    if tab_id is None:
        sys.exit(f"tab {TAB!r} not found")

    # Ensure the grid is large enough (both dimensions) before writing.
    need_rows = len(rows) + 1  # + header
    grid = {}
    if cur_rows < need_rows:
        grid["rowCount"] = need_rows + 50
    if cur_cols < len(HEADER):
        grid["columnCount"] = len(HEADER)
    if grid:
        fields = ",".join(f"gridProperties.{k}" for k in grid)
        svc.spreadsheets().batchUpdate(spreadsheetId=sheet_id, body={"requests": [{
            "updateSheetProperties": {
                "properties": {"sheetId": tab_id, "gridProperties": grid},
                "fields": fields,
            }}]}).execute()
        print(f"[export] grew grid -> {grid}")

    # Header (A1:Z1) then data region in chunks.
    svc.spreadsheets().values().update(
        spreadsheetId=sheet_id, range=f"{TAB}!A1",
        valueInputOption="RAW", body={"values": [HEADER]}).execute()

    written = 0
    for i in range(0, len(rows), CHUNK):
        chunk = rows[i:i + CHUNK]
        start = i + 2  # row 1 is the header
        svc.spreadsheets().values().update(
            spreadsheetId=sheet_id,
            range=f"{TAB}!A{start}",
            valueInputOption="RAW",
            body={"values": chunk}).execute()
        written += len(chunk)
        print(f"[export] wrote rows {start}..{start + len(chunk) - 1}")

    # If the DB shrank relative to the sheet, clear trailing stale rows.
    if cur_rows > need_rows:
        svc.spreadsheets().values().clear(
            spreadsheetId=sheet_id,
            range=f"{TAB}!A{need_rows + 1}:{LAST_COL}{cur_rows}").execute()
        print(f"[export] cleared stale rows {need_rows + 1}..{cur_rows}")

    print(f"[export] done: {written} rows synced to {TAB}")


if __name__ == "__main__":
    main()
