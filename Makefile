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
