#!/usr/bin/env python3
"""Append the captured upstream HTTP requests (http_dump_log) to the GW-New-Log tab.

One row per upstream call to Google (WebChannel handshake, long-poll GET, upstream
POSTs, /app page fetch, ...), as captured by the HTTP dump (debug_http) and persisted
by the service. Override the tab with GW_HTTP_DUMP_TAB. trace_id joins each call to the requests row that caused it, so the
`request_id` column links a dump straight to its GW-Request-Log row (one prompt
typically fans out to several calls).

Append-only, keyed by dump id: only rows with an id above the highest id already in
the tab are written, so rows survive DB retention and the tab only grows. If the tab
does not exist it is created with the header.

Columns follow the GUI CSV export (headers, decoded body) plus the join keys.
headers are redacted by the service (cookie/authorization values masked); body_decoded
is the form-decoded request body (the actual prompt payload) and is only present when
log_content was on at capture time. Cells are written RAW (never evaluated as formulas)
and clipped under the 50k-char Sheets cell limit.

Needs SIGNALS_SHEET_ID + GOOGLE_APPLICATION_CREDENTIALS (see .env.example).

Usage:
    python3 scripts/export_http_dumps.py            # append new dumps
    python3 scripts/export_http_dumps.py --dry-run  # report counts, write nothing
"""
import argparse
import datetime as dt
import os
import sqlite3
import sys

CELL_LIMIT = 49000
TAB = os.environ.get("GW_HTTP_DUMP_TAB", "GW-New-Log")
DB_PATH = os.environ.get("GW_DB_PATH", "data/gemini.db")
HEADER = [
    "id", "ts_utc", "request_id", "trace_id", "endpoint", "model",
    "transport", "method", "url", "host", "source_ip", "egress_ip",
    "body_total", "body_shown", "redacted", "headers", "body_decoded",
]
CHUNK = 500  # rows per append call (header/body cells make rows heavy)


def clip(s):
    if s and len(s) > CELL_LIMIT:
        return s[:CELL_LIMIT] + f"\n…[truncated {len(s) - CELL_LIMIT} chars]"
    return s or ""


def load_env(path=".env"):
    if not os.path.exists(path):
        return
    for line in open(path):
        line = line.strip()
        if "=" in line and not line.startswith("#"):
            k, _, v = line.partition("=")
            os.environ.setdefault(k.strip(), v.strip())


def research_table(con):
    """The research history table: http_dump_log, or (until the service restarts and
    migrates it) the earlier build's http_dumps, recognisable by its ts_ms column.
    Upstream's own http_dumps (the panel cache, column ts) is never read."""
    if con.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='http_dump_log'").fetchone():
        return "http_dump_log"
    if con.execute("SELECT COUNT(*) FROM pragma_table_info('http_dumps') WHERE name='ts_ms'").fetchone()[0]:
        return "http_dumps"
    return None


def fetch_rows(db_path, after_id=0):
    con = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    con.row_factory = sqlite3.Row
    table = research_table(con)
    if not table:
        con.close()
        return []
    # The LEFT JOIN picks the requests row with the same trace_id (one per inbound call).
    cur = con.execute(
        """SELECT d.id, d.ts_ms, r.id AS request_id, d.trace_id, r.endpoint, r.model,
                  d.transport, d.method, d.url, d.host, d.source_ip, d.egress_ip,
                  d.body_total, d.body_shown, d.redacted, d.headers, d.body_decoded
             FROM """ + table + """ d
             LEFT JOIN requests r ON r.trace_id = d.trace_id AND d.trace_id IS NOT NULL
            WHERE d.id > ?
            ORDER BY d.id""", (after_id,))
    out = []
    for r in cur:
        ts = dt.datetime.fromtimestamp(r["ts_ms"] / 1000, dt.timezone.utc).strftime("%Y-%m-%d %H:%M:%S.%f")[:-3]
        out.append([
            r["id"], ts, r["request_id"] if r["request_id"] is not None else "", r["trace_id"] or "",
            r["endpoint"] or "", r["model"] or "",
            r["transport"], r["method"], clip(r["url"]), r["host"] or "",
            r["source_ip"] or "", r["egress_ip"] or "",
            r["body_total"], r["body_shown"], r["redacted"],
            clip(r["headers"]), clip(r["body_decoded"]),
        ])
    con.close()
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args()

    load_env()
    sheet_id = os.environ.get("SIGNALS_SHEET_ID")
    if not sheet_id and not args.dry_run:
        sys.exit("SIGNALS_SHEET_ID not set (see .env / .env.example)")

    if args.dry_run:
        rows = fetch_rows(DB_PATH)
        linked = sum(1 for r in rows if r[2] != "")
        bodies = sum(1 for r in rows if r[-1])
        print(f"[dumps] {len(rows)} dumps in {DB_PATH}: {linked} linked to a request, {bodies} with a decoded body")
        print("[dumps] dry run: nothing written")
        return

    from google.oauth2 import service_account
    from googleapiclient.discovery import build

    creds = service_account.Credentials.from_service_account_file(
        os.environ["GOOGLE_APPLICATION_CREDENTIALS"],
        scopes=["https://www.googleapis.com/auth/spreadsheets"],
    )
    svc = build("sheets", "v4", credentials=creds)
    ss = svc.spreadsheets()

    meta = ss.get(spreadsheetId=sheet_id).execute()
    titles = {s["properties"]["title"] for s in meta["sheets"]}
    if TAB not in titles:
        ss.batchUpdate(spreadsheetId=sheet_id, body={"requests": [{
            "addSheet": {"properties": {"title": TAB,
                                        "gridProperties": {"columnCount": len(HEADER), "frozenRowCount": 1}}}}]}).execute()
        ss.values().update(spreadsheetId=sheet_id, range=f"'{TAB}'!A1",
                           valueInputOption="RAW", body={"values": [HEADER]}).execute()
        print(f"[dumps] created tab {TAB}")

    # A tab that exists but is empty (created by hand) gets the header first.
    head = ss.values().get(spreadsheetId=sheet_id, range=f"'{TAB}'!A1:A1").execute().get("values", [])
    if not head:
        ss.values().update(spreadsheetId=sheet_id, range=f"'{TAB}'!A1",
                           valueInputOption="RAW", body={"values": [HEADER]}).execute()
        print(f"[dumps] wrote header to empty tab {TAB}")

    # Highest dump id already in the tab: append strictly after it.
    col = ss.values().get(spreadsheetId=sheet_id, range=f"'{TAB}'!A2:A").execute().get("values", [])
    max_id = max((int(v[0]) for v in col if v and str(v[0]).isdigit()), default=0)

    rows = fetch_rows(DB_PATH, after_id=max_id)
    linked = sum(1 for r in rows if r[2] != "")
    print(f"[dumps] sheet has up to id {max_id}; {len(rows)} new dumps ({linked} linked to a request)")
    for i in range(0, len(rows), CHUNK):
        chunk = rows[i:i + CHUNK]
        ss.values().append(spreadsheetId=sheet_id, range=f"'{TAB}'!A1",
                           valueInputOption="RAW", insertDataOption="INSERT_ROWS",
                           body={"values": chunk}).execute()
        print(f"[dumps] appended ids {chunk[0][0]}..{chunk[-1][0]}")
    print(f"[dumps] done: {len(rows)} rows appended to {TAB}")


if __name__ == "__main__":
    main()
