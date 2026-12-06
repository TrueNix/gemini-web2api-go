BINARY ?= gemini-web2api-go

.PHONY: build update

# Build the binary from the current checkout.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$(BINARY)" .

# Update from source without downloading a release binary: fast-forward the
# checkout, rebuild, and atomically replace BINARY. The Go module cache is reused.
# Usage: make update BINARY=/path/to/gemini-web2api-go
update:
	git pull --ff-only
	@tmp="$(BINARY).new.$$$$"; \
	trap 'rm -f "$$tmp"' EXIT; \
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$$tmp" . && \
	chmod 755 "$$tmp" && \
	mv -f "$$tmp" "$(BINARY)" && \
	trap - EXIT && \
	echo "updated $(BINARY); restart the running process"

.PHONY: test-docs test-docs-check

# Regenerate the test inventory (docs/TESTS.md + docs/tests.tsv) from the Go suite.
# Preserves existing "What it verifies" text; new tests get a TODO to fill in.
test-docs:
	python3 scripts/gen_test_docs.py

# CI guard: fail if any test is undocumented, stale, or left as TODO.
test-docs-check:
	python3 scripts/gen_test_docs.py --check

.PHONY: signals signals-dry

# Sync docs/SIGNALS.md (source of truth) -> the Signals tab of the research Google Sheet.
# Needs SIGNALS_SHEET_ID + GOOGLE_APPLICATION_CREDENTIALS (see .env.example).
signals:
	python3 scripts/gen_signals.py

# Parse docs/SIGNALS.md and print counts without touching the sheet.
signals-dry:
	python3 scripts/gen_signals.py --dry-run

.PHONY: wire-signals wire-signals-dry

# Per-connection egress fingerprints (JA4/JA3/ALPN/SNI/...) from data/egress.pcap +
# data/tls-keys.log -> data/wire_signals.csv + the GW-Wire-Signals tab.
wire-signals:
	python3 scripts/extract_wire_signals.py

wire-signals-dry:
	python3 scripts/extract_wire_signals.py --dry-run

.PHONY: http-dumps http-dumps-dry

# Captured upstream HTTP requests (http_dump_log table) -> GW-New-Log tab, append-only
# by dump id; request_id joins each call to its GW-Request-Log row via trace_id.
http-dumps:
	python3 scripts/export_http_dumps.py

http-dumps-dry:
	python3 scripts/export_http_dumps.py --dry-run
