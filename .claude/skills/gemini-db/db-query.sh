#!/usr/bin/env bash
# Query the gemini-web2api-go request log for signal coverage and analytics.
# Aggregate-only: never dumps raw prompts, responses, or caller IPs.
#
# Usage:  ./db-query.sh <question> [db_path]
#   db_path defaults to $GEMINI_DB, else data/gemini.db (relative to repo root).
set -euo pipefail

Q="${1:-help}"
DB="${2:-${GEMINI_DB:-data/gemini.db}}"

if [[ "$Q" == "help" || "$Q" == "-h" || "$Q" == "--help" ]]; then
  cat <<'EOF'
gemini-db — question-driven sqlite checks over the requests table.

  total      total rows + date range + success/fail split
  coverage   per-signal data presence (which of the SIGNALS.md signals have data)
  status     status-code distribution (note: upstream 302/429 live in `error`, not `status`)
  errors     502/error buckets (IP block, rate limit, cookie, etc.)
  callers    caller fingerprint: distinct IPs + SDK lang/runtime/version breakdown
  models     requested vs served model (silent-downgrade detection)
  downgrades downgrade column: ok / rename / downgrade (captured per request)
  refusals   refused flag: refusal rate overall and among successful responses
  proxies    per-proxy request count and success rate (egress quality)
  accounts   per-account usage
  latency    TTFB / total latency stats (successful rows only)
  content    prompt/response/reasoning body coverage
  volume     requests per day

Run: ./db-query.sh <question> [db_path]
EOF
  exit 0
fi

if [[ ! -f "$DB" ]]; then echo "db not found: $DB" >&2; exit 1; fi
command -v sqlite3 >/dev/null || { echo "sqlite3 not installed" >&2; exit 1; }

run() { sqlite3 -box "$DB" "$1"; }

case "$Q" in
  total)
    run "SELECT COUNT(*) AS requests,
           datetime(MIN(ts),'unixepoch') AS first,
           datetime(MAX(ts),'unixepoch') AS last,
           SUM(status=200) AS ok, SUM(status<>200) AS failed FROM requests;"
    ;;
  coverage)
    run "SELECT 'caller IP/UA/headers' AS signal, SUM(client_ip<>'') AS rows_with_data FROM requests
         UNION ALL SELECT 'x-stainless-* (OpenAI SDK)', SUM(client_headers LIKE '%x-stainless%') FROM requests
         UNION ALL SELECT 'x-goog-api-client', SUM(client_headers LIKE '%x-goog-api-client%') FROM requests
         UNION ALL SELECT 'sec-ch-ua (browser)', SUM(client_headers LIKE '%sec-ch-ua%') FROM requests
         UNION ALL SELECT 'openai-org/project', SUM(client_headers LIKE '%openai-org%' OR client_headers LIKE '%openai-project%') FROM requests
         UNION ALL SELECT 'prompt_body', SUM(prompt_body<>'') FROM requests
         UNION ALL SELECT 'response_body', SUM(response_body<>'') FROM requests
         UNION ALL SELECT 'reasoning_body (CoT)', SUM(reasoning_body<>'') FROM requests
         UNION ALL SELECT 'tokens (in/out)', SUM(prompt_tokens>0) FROM requests
         UNION ALL SELECT 'latency (ttfb/total)', SUM(total_ms>0) FROM requests
         UNION ALL SELECT 'served model (downgrade)', SUM(upstream_model<>'' AND upstream_model<>model) FROM requests
         UNION ALL SELECT 'proxy/egress', SUM(proxy_id>0) FROM requests
         UNION ALL SELECT 'account', SUM(account_id>0) FROM requests
         UNION ALL SELECT 'upstream 302 block (in error)', SUM(error LIKE '%HTTP 302%') FROM requests
         UNION ALL SELECT 'local rate-limit (in error)', SUM(error LIKE '%rph limit%' OR error LIKE '%slot full%') FROM requests;"
    ;;
  status)
    run "SELECT status, COUNT(*) AS n, round(100.0*COUNT(*)/(SELECT COUNT(*) FROM requests),1) AS pct
         FROM requests GROUP BY status ORDER BY n DESC;"
    ;;
  errors)
    run "SELECT substr(error,1,50) AS error_prefix, COUNT(*) AS n
         FROM requests WHERE status<>200 AND error<>'' GROUP BY error_prefix ORDER BY n DESC LIMIT 15;"
    ;;
  callers)
    echo "distinct caller IPs:"; run "SELECT COUNT(DISTINCT client_ip) AS distinct_ips FROM requests WHERE client_ip<>'';"
    echo "SDK language:"; run "SELECT json_extract(client_headers,'\$.\"x-stainless-lang\"') AS lang, COUNT(*) n
         FROM requests WHERE client_headers LIKE '%x-stainless-lang%' GROUP BY lang ORDER BY n DESC;"
    echo "SDK runtime:"; run "SELECT json_extract(client_headers,'\$.\"x-stainless-runtime-version\"') AS runtime, COUNT(*) n
         FROM requests WHERE client_headers LIKE '%x-stainless-runtime%' GROUP BY runtime ORDER BY n DESC LIMIT 10;"
    echo "SDK version:"; run "SELECT json_extract(client_headers,'\$.\"x-stainless-package-version\"') AS ver, COUNT(*) n
         FROM requests WHERE client_headers LIKE '%x-stainless-package-version%' GROUP BY ver ORDER BY n DESC LIMIT 10;"
    ;;
  models)
    run "SELECT model AS requested, upstream_model AS served, COUNT(*) AS n
         FROM requests WHERE upstream_model<>'' AND upstream_model<>model
         GROUP BY requested, served ORDER BY n DESC LIMIT 20;"
    ;;
  downgrades)
    run "SELECT COALESCE(NULLIF(downgrade,''),'(not recorded)') AS downgrade_class, COUNT(*) AS n
         FROM requests GROUP BY downgrade_class ORDER BY n DESC;"
    ;;
  refusals)
    run "SELECT SUM(refused) AS refusals, COUNT(*) AS total,
           round(100.0*SUM(refused)/NULLIF(COUNT(*),0),2) AS pct_all,
           round(100.0*SUM(refused)/NULLIF(SUM(status=200),0),2) AS pct_of_200
         FROM requests;"
    ;;
  proxies)
    run "SELECT COALESCE(NULLIF(proxy_name,''),'(direct)') AS egress, COUNT(*) AS n,
           SUM(status=200) AS ok, round(100.0*SUM(status=200)/COUNT(*),1) AS pct_ok
         FROM requests GROUP BY egress ORDER BY n DESC LIMIT 20;"
    ;;
  accounts)
    run "SELECT COALESCE(NULLIF(account_label,''), 'anon/none') AS account, COUNT(*) AS n,
           SUM(status=200) AS ok FROM requests GROUP BY account ORDER BY n DESC LIMIT 20;"
    ;;
  latency)
    run "SELECT COUNT(*) AS ok_rows, round(AVG(ttfb_ms)) AS avg_ttfb_ms,
           round(AVG(total_ms)) AS avg_total_ms, MIN(total_ms) AS min_total, MAX(total_ms) AS max_total
         FROM requests WHERE status=200 AND total_ms>0;"
    ;;
  content)
    run "SELECT SUM(prompt_body<>'') AS prompts, SUM(response_body<>'') AS responses,
           SUM(reasoning_body<>'') AS cot, round(AVG(NULLIF(prompt_chars,0))) AS avg_prompt_chars
         FROM requests;"
    ;;
  volume)
    run "SELECT date(ts,'unixepoch') AS day, COUNT(*) AS n, SUM(status=200) AS ok
         FROM requests GROUP BY day ORDER BY day;"
    ;;
  *)
    echo "unknown question: $Q (try: ./db-query.sh help)" >&2; exit 1 ;;
esac
