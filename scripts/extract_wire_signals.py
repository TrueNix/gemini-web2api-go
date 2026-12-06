#!/usr/bin/env python3
"""Extract per-connection wire signals from the rig's egress capture -> GW-Wire-Signals tab.

Phase 1 of the wire-signal pipeline: everything here comes from the UNENCRYPTED part
of TLS (the ClientHello / ServerHello are cleartext even in TLS 1.3), so no
decryption and no Wireshark are needed. This is what Google's TLS terminator sees
before a single byte of HTTP: the handshake fingerprint (JA3 / JA4), SNI, the ALPN
offer, TLS versions, groups and key shares, plus the connection envelope (which
egress, bytes up/down, duration).

Inputs (all local, all gitignored under data/):
  data/egress.pcap     tcpdump capture (classic pcap; Ethernet / null / raw IP)
  data/tls-keys.log    the rig's --tls-keylog output
  data/gemini.db       the requests table + proxy pool (read-only)

How a connection is attributed to the rig: every rig TLS session writes its
ClientHello random into tls-keys.log. A captured connection whose ClientHello
random is in that file is the rig's; everything else on the interface (your
browser, other apps) is ignored. Exact, not heuristic.

Egress naming: a connection to :443 with no tunnel preamble is "direct". A
connection that opens with a SOCKS5 or HTTP CONNECT preamble went through a proxy;
it is matched to a proxy-pool entry by gateway host:port (+ the proxy username,
used in memory only). Proxy credentials are never written anywhere.

Linking to requests: there is no shared request id between the pcap and the DB, so
each connection lists the request ids whose [ts - total_ms, ts] window overlaps it
on the same egress path. Connections are pooled/reused, so one connection can
serve many requests and vice versa.

Accumulation: the CSV and the sheet tab are a running log across captures. Each run
merges by conn_id (ClientHello random prefix): new connections are appended, ones seen
again are refreshed in place, everything else is kept. Restarting tcpdump with -w
truncates the pcap, so the tab is the only durable record — never clear it by hand.

Usage:
    python3 scripts/extract_wire_signals.py              # parse + merge into CSV + sheet tab
    python3 scripts/extract_wire_signals.py --dry-run    # parse + print summary, write nothing
    python3 scripts/extract_wire_signals.py --overwrite  # replace CSV/tab with this capture only
    python3 scripts/extract_wire_signals.py --pcap a.pcap --pcap b.pcap
"""
import argparse
import base64
import bisect
import csv
import datetime as dt
import hashlib
import ipaddress
import os
import shutil
import socket
import sqlite3
import struct
import subprocess
import sys
from collections import Counter, defaultdict
from urllib.parse import urlsplit

TAB = "GW-Wire-Signals"
DB_PATH = os.environ.get("GW_DB_PATH", "data/gemini.db")
CAP = 65536          # bytes of stream kept per direction per flow (preamble + hello fit easily)
SLACK = 2.0          # seconds of slack when overlapping connections with request windows

# conn_id = first 16 hex of the ClientHello random: unique per connection and stable across
# runs, so the tab/CSV accumulate across captures (the random is cleartext on the wire; only
# the keylog line pairing it with a secret is sensitive).
HEADER = [
    "conn_id", "start_utc", "duration_ms", "egress", "first_hop", "local_src", "tunnel", "tunnel_target",
    "sni", "client_impl (by code path)", "tls_versions_offered", "alpn_offered",
    "ja4", "ja3_hash", "ja3", "cipher_count", "ext_count", "groups_offered", "key_share",
    "ext_order", "server_version", "server_cipher", "server_key_share",
    "bytes_up", "bytes_down", "packets", "linked_request_ids (time+path overlap)",
    # Derived columns: recomputed by enrich() on every run, for old rows too (pure functions of
    # the row's handshake fields + the requests DB), so they never go stale or drift.
    "fingerprint_family (from extensions)", "browser_markers", "automation_markers",
    "tls_vs_ua (by code path)", "upstream_ua (by code path)", "concurrent_conns_same_path",
    "linked_requests", "signed_in", "account_ids", "proxy_names (DB)",
    "models_requested", "upstream_models_served", "upstream_model_ids", "outcomes",
    "downgrades", "refused", "ttfb_ms_median", "total_ms_median",
    "prompt_chars_total", "response_chars_total", "requests_per_min",
    "caveat",
    # Decrypted exact per-connection counts. Filled only by the optional --decrypt pass
    # (needs the keylog + tshark; decrypts solely to COUNT request streams, never stores content).
    # Placed AFTER caveat so they sit outside ENRICHED: enrich() blanks every ENRICHED column on
    # each run, and these must survive a plain (non-decrypt) run. merge() carries them forward too.
    "http2_requests (decrypted)", "processSession_posts (decrypted)",
    "prompts_exact (nearest decrypted POST)",
]
ENRICHED = HEADER[HEADER.index("fingerprint_family (from extensions)"):HEADER.index("caveat")]
# Columns computed only by --decrypt: merge() keeps the old value when a re-run supplies none,
# so decrypting once persists even through later plain runs of the same (or a truncated) pcap.
STICKY = ["http2_requests (decrypted)", "processSession_posts (decrypted)",
          "prompts_exact (nearest decrypted POST)"]

# Extension markers (hex ids as they appear in ext_order). Browsers send GREASE and ECH GREASE;
# Chrome adds ALPS, Firefox delegated credentials / record_size_limit; Go's crypto/tls sends
# signature_algorithms_cert and offers the hybrid groups SecP256r1MLKEM768 / SecP384r1MLKEM1024
# (0x11eb / 0x11ed) that no shipping browser offers.
BROWSER_EXT = {"grease": "GREASE", "fe0d": "ECH-GREASE", "44cd": "ALPS", "4469": "ALPS(old)",
               "001b": "cert-compress", "0023": "session-ticket", "0022": "delegated-creds",
               "001c": "record-size-limit"}
GO_EXT = {"0032": "sig-algs-cert"}
GO_GROUPS = {"0x11eb": "SecP256r1MLKEM768", "0x11ed": "SecP384r1MLKEM1024"}

# The User-Agent the rig sends UPSTREAM to Google, set by applyBrowserHeaders (client.go).
# It is a code-path constant, not on the wire (encrypted HTTP/2) and not stored per request:
# Chrome 146 by default, Firefox 147 when the firefox_fingerprint toggle is on. Kept in sync
# with the ChromeUA / FirefoxUA constants in internal/app/client.go.
CHROME_UA = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
             "(KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36")
FIREFOX_UA = "Mozilla/5.0 (X11; Linux x86_64; rv:147.0) Gecko/20100101 Firefox/147.0"

# Builds with --tls-keylog before the ForceAttemptHTTP2 fix sent proxied ClientHellos with
# no ALPN extension at all (net/http disables HTTP/2 when a TLSClientConfig is set). Those
# fingerprints were caused by the measurement, not by the rig, so they are flagged.
PREFIX_ARTIFACT = ("proxied ClientHello without ALPN: --tls-keylog artifact of builds before "
                   "the HTTP/2 fix; NOT the rig's normal fingerprint, do not cite")

GREASE = {0x0A0A + 0x1010 * i for i in range(16)}
GROUPS = {0x001D: "x25519", 0x0017: "secp256r1", 0x0018: "secp384r1", 0x0019: "secp521r1",
          0x001E: "x448", 0x11EC: "X25519MLKEM768", 0x6399: "X25519Kyber768Draft00",
          0x0100: "ffdhe2048", 0x0101: "ffdhe3072"}
VERSIONS = {0x0304: "TLS1.3", 0x0303: "TLS1.2", 0x0302: "TLS1.1", 0x0301: "TLS1.0"}
JA4_VER = {0x0304: "13", 0x0303: "12", 0x0302: "11", 0x0301: "10", 0x0300: "s3",
           0x0002: "s2", 0xFEFF: "d1", 0xFEFD: "d2", 0xFEFC: "d3"}
CIPHERS = {0x1301: "TLS_AES_128_GCM_SHA256", 0x1302: "TLS_AES_256_GCM_SHA384",
           0x1303: "TLS_CHACHA20_POLY1305_SHA256", 0xC02B: "ECDHE_ECDSA_AES128_GCM",
           0xC02F: "ECDHE_RSA_AES128_GCM", 0xC02C: "ECDHE_ECDSA_AES256_GCM",
           0xC030: "ECDHE_RSA_AES256_GCM", 0xCCA9: "ECDHE_ECDSA_CHACHA20",
           0xCCA8: "ECDHE_RSA_CHACHA20"}


# ─── pcap / link / network / transport parsing (no dependencies) ─────────────

def read_pcap(path):
    """Yield (ts, linktype, frame) from a classic pcap. Stops cleanly at a truncated
    tail, so it is safe to run while tcpdump is still writing the file."""
    with open(path, "rb") as f:
        gh = f.read(24)
        if len(gh) < 24:
            return
        magic = gh[:4]
        if magic == b"\xd4\xc3\xb2\xa1":
            endian, nano = "<", False
        elif magic == b"\xa1\xb2\xc3\xd4":
            endian, nano = ">", False
        elif magic == b"\x4d\x3c\xb2\xa1":
            endian, nano = "<", True
        elif magic == b"\xa1\xb2\x3c\x4d":
            endian, nano = ">", True
        else:
            sys.exit(f"{path}: not a classic pcap (magic {magic.hex()}); pcapng is not supported")
        linktype = struct.unpack(endian + "I", gh[20:24])[0]
        rec = struct.Struct(endian + "IIII")
        div = 1e9 if nano else 1e6
        while True:
            h = f.read(16)
            if len(h) < 16:
                return
            sec, frac, incl, _orig = rec.unpack(h)
            frame = f.read(incl)
            if len(frame) < incl:
                return
            yield sec + frac / div, linktype, frame


def l3(linktype, frame):
    """-> (ip_version, ip_bytes) or None."""
    if linktype == 1:  # Ethernet (+ VLAN tags)
        if len(frame) < 14:
            return None
        etype, off = struct.unpack("!H", frame[12:14])[0], 14
        while etype in (0x8100, 0x88A8) and len(frame) >= off + 4:
            etype, off = struct.unpack("!H", frame[off + 2:off + 4])[0], off + 4
        if etype == 0x0800:
            return 4, frame[off:]
        if etype == 0x86DD:
            return 6, frame[off:]
        return None
    if linktype in (0, 108):        # BSD null / OpenBSD loop: 4-byte family header
        body = frame[4:]
    elif linktype in (12, 101, 228, 229):  # raw IP
        body = frame
    else:
        return None
    if body and body[0] >> 4 in (4, 6):
        return body[0] >> 4, body
    return None


def l4(ver, b):
    """-> (proto, src_ip, dst_ip, l4_bytes) or None (non-first fragments skipped)."""
    if ver == 4:
        if len(b) < 20:
            return None
        ihl = (b[0] & 0x0F) * 4
        total = struct.unpack("!H", b[2:4])[0]
        if struct.unpack("!H", b[6:8])[0] & 0x1FFF:
            return None
        end = total if 0 < total <= len(b) else len(b)
        return (b[9], str(ipaddress.IPv4Address(b[12:16])),
                str(ipaddress.IPv4Address(b[16:20])), b[ihl:end])
    if len(b) < 40:
        return None
    plen, nxt = struct.unpack("!H", b[4:6])[0], b[6]
    end = min(len(b), 40 + plen) if plen else len(b)
    off = 40
    while nxt in (0, 43, 60) and off + 8 <= end:   # hop-by-hop, routing, dest-opts
        nxt, off = b[off], off + (b[off + 1] + 1) * 8
    if nxt == 44:
        return None
    return (nxt, str(ipaddress.IPv6Address(b[8:24])),
            str(ipaddress.IPv6Address(b[24:40])), b[off:end])


def dns_name(p, off):
    """Decode a possibly-compressed DNS name -> (name, offset after it)."""
    labels, end, hops = [], None, 0
    while off < len(p):
        n = p[off]
        if n == 0:
            off += 1
            break
        if n & 0xC0 == 0xC0:
            if off + 1 >= len(p) or hops > 8:
                return "", len(p)
            if end is None:
                end = off + 2
            off, hops = ((n & 0x3F) << 8) | p[off + 1], hops + 1
            continue
        labels.append(p[off + 1:off + 1 + n].decode("ascii", "replace"))
        off += 1 + n
    return ".".join(labels), (end if end is not None else off)


def dns_answers(p):
    """DNS response -> [(ip, queried_name)] for A / AAAA answers."""
    out = []
    try:
        flags, qd, an = struct.unpack("!HHH", p[2:8])
        if not flags & 0x8000:
            return out
        off, qname = 12, ""
        for i in range(qd):
            name, off = dns_name(p, off)
            qname = qname or name
            off += 4
        for _ in range(an):
            _, off = dns_name(p, off)
            rtype, _c, _t, rdlen = struct.unpack("!HHIH", p[off:off + 10])
            off += 10
            rdata, off = p[off:off + rdlen], off + rdlen
            if rtype == 1 and rdlen == 4:
                out.append((str(ipaddress.IPv4Address(rdata)), qname.lower()))
            elif rtype == 28 and rdlen == 16:
                out.append((str(ipaddress.IPv6Address(rdata)), qname.lower()))
    except (struct.error, IndexError, ValueError):
        pass
    return out


class Flow:
    __slots__ = ("client", "first", "last", "pkts", "isn", "segs", "kept", "seen", "bytes")

    def __init__(self, ts):
        self.client, self.first, self.last, self.pkts = None, ts, ts, 0
        self.isn = {"c": None, "s": None}
        self.segs = {"c": {}, "s": {}}
        self.kept = {"c": 0, "s": 0}
        self.seen = {"c": set(), "s": set()}
        self.bytes = {"c": 0, "s": 0}

    def add(self, d, seq, data):
        k = (seq, len(data))
        if k in self.seen[d]:          # retransmission
            return
        self.seen[d].add(k)
        self.bytes[d] += len(data)
        if self.kept[d] < CAP:
            self.segs[d][seq] = data
            self.kept[d] += len(data)

    def stream(self, d):
        """Reassemble the start of one direction, stopping at the first gap."""
        segs = self.segs[d]
        if not segs:
            return b""
        base = self.isn[d] if self.isn[d] is not None else min(segs)
        out = bytearray()
        for rel, data in sorted(((s - base) % 2 ** 32, p) for s, p in segs.items()):
            if rel > len(out):
                break
            if rel + len(data) > len(out):
                out += data[len(out) - rel:]
            if len(out) >= CAP:
                break
        return bytes(out)


def scan(pcaps, server_ports):
    flows, dns, packets = {}, {}, 0
    for path in pcaps:
        for ts, lt, frame in read_pcap(path):
            packets += 1
            r = l3(lt, frame)
            q = r and l4(*r)
            if not q:
                continue
            proto, src, dst, seg = q
            if proto == 17:
                if len(seg) >= 8 and struct.unpack("!H", seg[0:2])[0] == 53:
                    for ip, name in dns_answers(seg[8:]):
                        dns.setdefault(ip, name)
                continue
            if proto != 6 or len(seg) < 20:
                continue
            sport, dport, seq = struct.unpack("!HHI", seg[:8])
            if sport not in server_ports and dport not in server_ports:
                continue
            flags, data = seg[13], seg[(seg[12] >> 4) * 4:]
            a, b = (src, sport), (dst, dport)
            key = (a, b) if a <= b else (b, a)
            f = flows.get(key)
            if f is None:
                f = flows[key] = Flow(ts)
                if flags & 0x02 and not flags & 0x10:
                    f.client = a
                elif dport in server_ports and sport not in server_ports:
                    f.client = a
                elif sport in server_ports and dport not in server_ports:
                    f.client = b
                else:
                    f.client = a
            d = "c" if a == f.client else "s"
            if flags & 0x02:
                f.isn[d] = (seq + 1) % 2 ** 32
            if data:
                f.add(d, seq, data)
            f.last, f.pkts = ts, f.pkts + 1
    return flows, dns, packets


# ─── TLS handshake parsing + fingerprints ────────────────────────────────────

def find_hello(stream, hs_type):
    """First TLS handshake of hs_type (1=ClientHello, 2=ServerHello) -> (offset, body).
    Joins a handshake split across several records. body is None if truncated."""
    i, n = 0, len(stream)
    while True:
        i = stream.find(b"\x16\x03", i)
        if i < 0 or i + 6 > n:
            return None, None
        if stream[i + 2] <= 0x04 and stream[i + 5] == hs_type:
            buf, j = bytearray(), i
            while j + 5 <= n and stream[j] == 0x16:
                rlen = struct.unpack("!H", stream[j + 3:j + 5])[0]
                buf += stream[j + 5:j + 5 + rlen]
                j += 5 + rlen
                if len(buf) >= 4 and len(buf) >= 4 + int.from_bytes(buf[1:4], "big"):
                    return i, bytes(buf[4:4 + int.from_bytes(buf[1:4], "big")])
            return i, None
        i += 1


def u16s(data, prefix):
    if not data or len(data) < prefix:
        return []
    body = data[prefix:prefix + int.from_bytes(data[:prefix], "big")]
    return [int.from_bytes(body[k:k + 2], "big") for k in range(0, len(body) - 1, 2)]


def parse_client_hello(h):
    legacy, o = int.from_bytes(h[0:2], "big"), 2
    random, o = h[o:o + 32], o + 32
    o += 1 + h[o]
    cs_len = int.from_bytes(h[o:o + 2], "big")
    o += 2
    ciphers = [int.from_bytes(h[o + k:o + k + 2], "big") for k in range(0, cs_len, 2)]
    o += cs_len
    o += 1 + h[o]
    exts = []
    if o + 2 <= len(h):
        end = min(len(h), o + 2 + int.from_bytes(h[o:o + 2], "big"))
        o += 2
        while o + 4 <= end:
            t, ln = struct.unpack("!HH", h[o:o + 4])
            exts.append((t, h[o + 4:o + 4 + ln]))
            o += 4 + ln
    return legacy, random, ciphers, exts


def parse_server_hello(h):
    ver, o = int.from_bytes(h[0:2], "big"), 34
    o += 1 + h[o]
    cipher, group = int.from_bytes(h[o:o + 2], "big"), None
    o += 3
    if o + 2 <= len(h):
        end = min(len(h), o + 2 + int.from_bytes(h[o:o + 2], "big"))
        o += 2
        while o + 4 <= end:
            t, ln = struct.unpack("!HH", h[o:o + 4])
            d = h[o + 4:o + 4 + ln]
            o += 4 + ln
            if t == 43 and ln == 2:
                ver = int.from_bytes(d, "big")
            elif t == 51 and ln >= 2:
                group = int.from_bytes(d[:2], "big")
    return ver, cipher, group


def alpn_values(data):
    out = []
    if data and len(data) >= 2:
        body, i = data[2:2 + int.from_bytes(data[:2], "big")], 0
        while i < len(body):
            out.append(body[i + 1:i + 1 + body[i]])
            i += 1 + body[i]
    return out


def sni_name(data):
    try:
        if data[2] != 0:
            return ""
        return data[5:5 + int.from_bytes(data[3:5], "big")].decode("ascii", "replace")
    except IndexError:
        return ""


def key_share_groups(data):
    out = []
    if data and len(data) >= 2:
        body, i = data[2:2 + int.from_bytes(data[:2], "big")], 0
        while i + 4 <= len(body):
            out.append(int.from_bytes(body[i:i + 2], "big"))
            i += 4 + int.from_bytes(body[i + 2:i + 4], "big")
    return out


def gname(g):
    return "grease" if g in GREASE else GROUPS.get(g, f"0x{g:04x}")


def fingerprints(legacy, ciphers, exts):
    """-> (ja3_string, ja3_md5, ja4). JA3 per Salesforce; JA4 per FoxIO (TCP, 't')."""
    emap = dict(exts)
    c = [x for x in ciphers if x not in GREASE]
    e = [t for t, _ in exts if t not in GREASE]
    groups = [g for g in u16s(emap.get(10), 2) if g not in GREASE]
    pf = list(emap[11][1:1 + emap[11][0]]) if emap.get(11) else []
    ja3 = ",".join([str(legacy), "-".join(map(str, c)), "-".join(map(str, e)),
                    "-".join(map(str, groups)), "-".join(map(str, pf))])
    vers = [v for v in u16s(emap.get(43), 1) if v not in GREASE]
    ver = JA4_VER.get(max(vers) if vers else legacy, "00")
    alpn = alpn_values(emap.get(16))
    a_alpn = "00"
    if alpn and alpn[0]:
        first, last = chr(alpn[0][0]), chr(alpn[0][-1])
        if first.isascii() and first.isalnum() and last.isascii() and last.isalnum():
            a_alpn = first + last
        else:
            hx = alpn[0].hex()
            a_alpn = hx[0] + hx[-1]
    a = f"t{ver}{'d' if 0 in emap else 'i'}{min(len(c), 99):02d}{min(len(e), 99):02d}{a_alpn}"
    b = hashlib.sha256(",".join(sorted(f"{x:04x}" for x in c)).encode()).hexdigest()[:12] if c else "0" * 12
    sigs = [s for s in u16s(emap.get(13), 2) if s not in GREASE]
    c_str = ",".join(sorted(f"{x:04x}" for x in e if x not in (0x0000, 0x0010)))
    if sigs:
        c_str += "_" + ",".join(f"{s:04x}" for s in sigs)
    c_part = hashlib.sha256(c_str.encode()).hexdigest()[:12] if e else "0" * 12
    return ja3, hashlib.md5(ja3.encode()).hexdigest(), f"{a}_{b}_{c_part}"


def parse_preamble(pre):
    """Client bytes before the ClientHello -> (tunnel, target, proxy_user).
    proxy_user is only used in memory to identify the pool entry; never written out."""
    if not pre:
        return "none", "", ""
    try:
        if pre.startswith(b"CONNECT "):
            lines = pre.split(b"\r\n\r\n", 1)[0].decode("latin-1", "replace").split("\r\n")
            parts = lines[0].split(" ")
            user = ""
            for ln in lines[1:]:
                if ln.lower().startswith("proxy-authorization:") and "basic" in ln.lower():
                    user = base64.b64decode(ln.split()[-1]).decode("latin-1").split(":", 1)[0]
            return "http-connect", parts[1] if len(parts) > 1 else "", user
        if pre[0] == 0x05:
            user, o = "", 2 + pre[1]
            if o < len(pre) and pre[o] == 0x01:                 # RFC 1929 user/pass
                ulen = pre[o + 1]
                user = pre[o + 2:o + 2 + ulen].decode("latin-1", "replace")
                o += 3 + ulen + pre[o + 2 + ulen]
            target = ""
            if pre[o:o + 3] == b"\x05\x01\x00":
                atyp, q = pre[o + 3], o + 4
                if atyp == 1:
                    host, q = str(ipaddress.IPv4Address(pre[q:q + 4])), q + 4
                elif atyp == 4:
                    host, q = str(ipaddress.IPv6Address(pre[q:q + 16])), q + 16
                else:
                    host, q = pre[q + 1:q + 1 + pre[q]].decode("ascii", "replace"), q + 1 + pre[q]
                target = f"{host}:{int.from_bytes(pre[q:q + 2], 'big')}"
            return "socks5", target, user
    except (IndexError, ValueError):
        return "unparsed", "", ""
    return "unknown", "", ""


# ─── inputs: keylog, proxy pool, requests ────────────────────────────────────

def load_keylog(path):
    randoms = set()
    with open(path, errors="replace") as f:
        for line in f:
            parts = line.split()
            if len(parts) == 3 and not line.startswith("#"):
                randoms.add(parts[1].lower())
    return randoms


def load_pool(db):
    con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
    pool = []
    for pid, name, url in con.execute("SELECT id, name, url FROM proxies"):
        try:
            u = urlsplit(url or "")
            port = u.port or {"http": 80, "https": 443}.get(u.scheme, 1080)
        except ValueError:
            continue
        if u.hostname:
            pool.append({"name": name or f"proxy-{pid}", "host": u.hostname.lower(),
                         "port": port, "user": u.username or ""})
    con.close()
    return pool


def resolve_pool(pool, dns):
    """host -> set of IPs, from DNS answers seen in the capture plus a live lookup."""
    by_name = defaultdict(set)
    for ip, name in dns.items():
        by_name[name].add(ip)
    out = {}
    for p in pool:
        ips = set(by_name.get(p["host"], ()))
        try:
            ips |= {ai[4][0] for ai in socket.getaddrinfo(p["host"], None)}
        except OSError:
            pass
        out[p["host"]] = ips
    return out


def egress_name(dst, dport, tunnel, user, pool, ipmap):
    if tunnel == "none":
        return "direct"
    cands = [p for p in pool if p["port"] == dport and (p["host"] == dst or dst in ipmap.get(p["host"], ()))]
    if user:
        cands = [p for p in cands if p["user"] == user] or \
                [p for p in pool if p["port"] == dport and p["user"] == user] or cands
    names = sorted({p["name"] for p in cands})
    return "|".join(names) if names else f"proxy {dst}:{dport}"


def load_requests(db, t0, t1):
    con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
    rows = con.execute(
        """SELECT id, ts, COALESCE(total_ms, 0), COALESCE(proxy_name, '') FROM requests
            WHERE ts BETWEEN ? AND ?
              AND COALESCE(error, '') NOT LIKE 'proxy_unavailable%'""",  # never left the box
        (int(t0) - 600, int(t1) + 600)).fetchall()
    con.close()
    return [(rid, ts - ms / 1000.0 - SLACK, ts + SLACK, pname) for rid, ts, ms, pname in rows]


def linked(reqs, start, end, egress):
    names = set(egress.split("|"))
    ids = [rid for rid, s, e, p in reqs
           if s <= end and e >= start and
           ((egress == "direct" and p == "") or p in names or (egress.startswith("proxy ") and p))]
    if len(ids) > 25:
        return ",".join(map(str, ids[:25])) + f" (+{len(ids) - 25} more)"
    return ",".join(map(str, ids))


# ─── build rows ──────────────────────────────────────────────────────────────

def build(pcaps, keylog_path, db):
    pool = load_pool(db)
    server_ports = {443} | {p["port"] for p in pool}
    randoms = load_keylog(keylog_path)
    flows, dns, packets = scan(pcaps, server_ports)
    ipmap = resolve_pool(pool, dns)

    conns, other_tls = [], 0
    for key, f in flows.items():
        cstream = f.stream("c")
        off, ch = find_hello(cstream, 1)
        if ch is None:
            continue
        try:
            legacy, random, ciphers, exts = parse_client_hello(ch)
        except (IndexError, struct.error):
            continue
        if random.hex() not in randoms:
            other_tls += 1
            continue
        tunnel, target, user = parse_preamble(cstream[:off])
        server = key[1] if key[0] == f.client else key[0]
        conns.append((f, server, tunnel, target, user, legacy, random, ciphers, exts))

    t0 = min((c[0].first for c in conns), default=0)
    t1 = max((c[0].last for c in conns), default=0)
    reqs = load_requests(db, t0, t1) if conns else []

    rows = []
    for f, server, tunnel, target, user, legacy, random, ciphers, exts in sorted(
            conns, key=lambda c: c[0].first):
        emap = dict(exts)
        ja3, ja3h, ja4 = fingerprints(legacy, ciphers, exts)
        sver = scip = sgrp = ""
        _, sh = find_hello(f.stream("s"), 2)
        if sh:
            try:
                v, cph, g = parse_server_hello(sh)
                sver, scip = VERSIONS.get(v, f"0x{v:04x}"), CIPHERS.get(cph, f"0x{cph:04x}")
                sgrp = gname(g) if g is not None else ""
            except (IndexError, struct.error):
                pass
        egress = egress_name(server[0], server[1], tunnel, user, pool, ipmap)
        base = [
            random.hex()[:16],
            dt.datetime.fromtimestamp(f.first, dt.timezone.utc).strftime("%Y-%m-%d %H:%M:%S.%f")[:-3],
            int((f.last - f.first) * 1000),
            egress,
            f"{server[0]}:{server[1]}",
            # Source side of the connection as captured on this host, i.e. the rig's LOCAL
            # interface address (private/loopback). This is pre-NAT and pre-proxy: it is NOT
            # the public IP Google saw (direct = our NAT egress; proxied = the exit Google saw,
            # which never appears on our wire because the proxy originates that leg).
            f"{f.client[0]}:{f.client[1]}" if f.client else "",
            tunnel,
            target,
            sni_name(emap.get(0, b"")),
            "tls-client (impersonation profile)" if tunnel == "none" else "Go net/http (stdlib)",
            ",".join(VERSIONS.get(v, "grease" if v in GREASE else f"0x{v:04x}") for v in u16s(emap.get(43), 1)),
            ",".join(a.decode("ascii", "replace") for a in alpn_values(emap.get(16))) or "(none)",
            ja4, ja3h, ja3,
            len([c for c in ciphers if c not in GREASE]),
            len([t for t, _ in exts if t not in GREASE]),
            ",".join(gname(g) for g in u16s(emap.get(10), 2)),
            ",".join(gname(g) for g in key_share_groups(emap.get(51))),
            "-".join("grease" if t in GREASE else f"{t:04x}" for t, _ in exts),
            sver, scip, sgrp,
            f.bytes["c"], f.bytes["s"], f.pkts,
            linked(reqs, f.first - SLACK, f.last + SLACK, egress),
        ]
        rows.append(base + [""] * len(ENRICHED)
                    + [PREFIX_ARTIFACT if tunnel != "none" and 16 not in emap else ""]
                    + [""] * len(STICKY))
    stats = {"packets": packets, "tcp_flows": len(flows), "rig_tls": len(rows),
             "other_tls": other_tls, "keylog_sessions": len(randoms)}
    return rows, stats


def summarize(rows, stats):
    print(f"[wire] {stats['packets']} packets, {stats['tcp_flows']} TCP flows on TLS/proxy ports")
    print(f"[wire] {stats['rig_tls']} rig TLS connections (ClientHello random in keylog), "
          f"{stats['other_tls']} other TLS connections ignored (browser etc.)")
    missing = stats["keylog_sessions"] - stats["rig_tls"]
    if missing > 0:
        print(f"[wire] {missing} keylog sessions not found in the capture "
              f"(made before tcpdump started, or the capture missed them)")
    i_e, i_ja4, i_ja3, i_alpn = (HEADER.index(k) for k in ("egress", "ja4", "ja3_hash", "alpn_offered"))
    by = defaultdict(list)
    for r in rows:
        by["direct" if r[i_e] == "direct" else "proxied"].append(r)
    for path, rs in sorted(by.items()):
        print(f"\n  {path}: {len(rs)} connections")
        for ja4, n in Counter(r[i_ja4] for r in rs).most_common():
            print(f"    JA4 {ja4}  x{n}")
        print(f"    distinct JA3 hashes: {len({r[i_ja3] for r in rs})}")
        print(f"    ALPN offered: {dict(Counter(r[i_alpn] for r in rs))}")
        print(f"    egress: {dict(Counter(r[i_e] for r in rs))}")
        bad = sum(1 for r in rs if r[-1])
        if bad:
            print(f"    !! {bad} flagged: no ALPN = pre-fix --tls-keylog artifact; restart the rig "
                  f"on a fixed build and re-capture before citing proxied fingerprints")


# ─── enrichment (derived, recomputed every run) ──────────────────────────────

def classify(status, error, response_chars):
    """Outcome class of one request, same buckets as the deck / cls.sql."""
    e = error or ""
    if status == 200:
        return "served" if (response_chars or 0) > 0 else "empty_answer"
    for cls, needles in (
            ("our_self_throttle", ("rph limit reached",)),
            ("quota_exhausted", ("Resource has been exhausted",)),
            ("precondition_failed", ("Precondition check failed",)),
            ("signin_rejected", ("SNlM0e", "cookie 池", "ServiceLogin", "OSID", "accounts.google")),
            ("strict_model_downgrade", ("upstream answered with", "recently downgraded")),
            ("ip_block_302_sorry", ("sorry/index", "/sorry")),
            ("rate_429", ("429",)),
            ("silent_reject_1155", ("no content frame", "1155")),
            ("silent_reject_inner31", ("inner[31]",)),
            ("our_pool_empty", ("proxy_unavailable", "no proxy available", "all proxies")),
            ("timeout", ("timeout",)),
            ("transport", ("socks", "proxyconnect", "tls:", "EOF", "connection reset"))):
        if any(n in e for n in needles):
            return cls
    return f"http_{status}" if status else "other"


def _num(v):
    """Sheet reads come back as floats (15.0) and CSV as strings ('15.0'); normalise to int."""
    try:
        f = float(v)
        return int(f) if f.is_integer() else f
    except (TypeError, ValueError):
        return v


def _median(xs):
    xs = sorted(x for x in xs if x)
    return xs[len(xs) // 2] if xs else ""


def _utc_ts(s):
    return dt.datetime.strptime(str(s)[:23], "%Y-%m-%d %H:%M:%S.%f").replace(
        tzinfo=dt.timezone.utc).timestamp()


def enrich(rows, db=DB_PATH):
    """Fill the ENRICHED columns for every row (old captures included) from the row's own
    handshake fields and a read-only join to the requests DB on time + path overlap."""
    H = {h: i for i, h in enumerate(HEADER)}
    for r in rows:
        for c in ("duration_ms", "cipher_count", "ext_count", "bytes_up", "bytes_down", "packets"):
            r[H[c]] = _num(r[H[c]])
    spans = []
    for r in rows:
        try:
            s = _utc_ts(r[H["start_utc"]])
        except ValueError:
            spans.append(None)
            continue
        spans.append((s, s + float(r[H["duration_ms"]] or 0) / 1000.0, str(r[H["egress"]])))
    known = [x for x in spans if x]
    reqs = {}
    if known and os.path.exists(db):
        t0, t1 = min(x[0] for x in known), max(x[1] for x in known)
        con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
        for row in con.execute(
                """SELECT id, ts, COALESCE(total_ms,0), COALESCE(ttfb_ms,0), COALESCE(proxy_name,''),
                          account_id, COALESCE(model,''), COALESCE(upstream_model,''),
                          COALESCE(upstream_model_id,''), status, COALESCE(error,''),
                          COALESCE(prompt_chars,0), COALESCE(response_chars,0),
                          COALESCE(downgrade,''), COALESCE(refused,0)
                     FROM requests WHERE ts BETWEEN ? AND ?
                      AND COALESCE(error,'') NOT LIKE 'proxy_unavailable%'""",
                (int(t0) - 600, int(t1) + 600)):
            reqs[row[0]] = row
        con.close()

    def on_path(egress, pname):
        names = set(egress.split("|"))
        return (egress == "direct" and pname == "") or pname in names or (egress.startswith("proxy ") and pname)

    for i, r in enumerate(rows):
        ext = str(r[H["ext_order"]]).split("-")
        groups = str(r[H["groups_offered"]]).split(",")
        bm = [name for k, name in BROWSER_EXT.items() if k in ext]
        am = [name for k, name in GO_EXT.items() if k in ext] + [n for k, n in GO_GROUPS.items() if k in groups]
        if "grease" in ext and ("44cd" in ext or "4469" in ext):
            fam = "Chrome-like"
        elif "grease" not in ext and ("0022" in ext or "001c" in ext) and "fe0d" in ext:
            fam = "Firefox-like"
        elif "grease" not in ext and "fe0d" not in ext and am:
            fam = "Go crypto/tls"
        else:
            fam = "unknown"
        vals = {
            "fingerprint_family (from extensions)": fam,
            "browser_markers": ",".join(bm) or "(none)",
            "automation_markers": ",".join(am) or "(none)",
            # tls-client always pairs its profile with the matching UA; the stdlib (proxied) path
            # sends a browser UA from applyBrowserHeaders over Go's own handshake.
            "tls_vs_ua (by code path)": ("consistent: browser TLS profile + matching UA"
                                         if r[H["tunnel"]] == "none"
                                         else "MISMATCH: Go TLS handshake under a browser User-Agent"),
            # The UA Google saw. On the direct path the TLS family proves the profile, so the UA
            # is the matching constant. On the proxied (Go) path the UA is still a browser UA set
            # by applyBrowserHeaders, but which one tracks the runtime firefox_fingerprint toggle,
            # not recorded per connection, so we name both rather than guess.
            "upstream_ua (by code path)": (
                CHROME_UA if fam == "Chrome-like"
                else FIREFOX_UA if fam == "Firefox-like"
                else f"browser UA over Go TLS: {CHROME_UA} (default) or {FIREFOX_UA} (firefox toggle)"
                if fam == "Go crypto/tls" else ""),
        }
        sp = spans[i]
        if sp:
            s, e, eg = sp
            vals["concurrent_conns_same_path"] = sum(
                1 for j, o in enumerate(spans) if j != i and o and o[2] == eg and o[0] <= e and o[1] >= s)
            hit = [q for q in reqs.values()
                   if on_path(eg, q[4]) and (q[1] - q[2] / 1000.0 - SLACK) <= e + SLACK
                   and (q[1] + SLACK) >= s - SLACK]
            hit.sort(key=lambda q: q[0])
            n = len(hit)
            acc = sorted({q[5] for q in hit if q[5]})
            vals.update({
                "linked_requests": n,
                "signed_in": ("" if not n else "yes" if len(acc) and all(q[5] for q in hit)
                              else "mixed" if acc else "no (anonymous)"),
                "account_ids": ",".join(map(str, acc)),
                "proxy_names (DB)": ",".join(sorted({q[4] for q in hit if q[4]})) or ("direct" if n else ""),
                "models_requested": "; ".join(f"{k} x{v}" for k, v in Counter(q[6] for q in hit if q[6]).most_common()),
                "upstream_models_served": "; ".join(f"{k} x{v}" for k, v in Counter(q[7] for q in hit if q[7]).most_common()),
                "upstream_model_ids": ",".join(sorted({q[8] for q in hit if q[8]})),
                "outcomes": "; ".join(f"{k} x{v}" for k, v in
                                      Counter(classify(q[9], q[10], q[12]) for q in hit).most_common())
                            or "(no logged API request overlapped: page load, cookie refresh or warm-up)",
                "downgrades": sum(1 for q in hit if q[13] == "downgrade"),
                "refused": sum(1 for q in hit if q[14]),
                "ttfb_ms_median": _median([q[3] for q in hit]),
                "total_ms_median": _median([q[2] for q in hit]),
                "prompt_chars_total": sum(q[11] for q in hit),
                "response_chars_total": sum(q[12] for q in hit),
                "requests_per_min": round(n / max((e - s) / 60.0, 1 / 60.0), 2) if n else 0,
            })
        for k in ENRICHED:
            r[H[k]] = vals.get(k, "")
    return rows


# ─── optional decrypted per-connection counts (--decrypt) ────────────────────
#
# Uses tshark + the TLS keylog to DECRYPT the HTTP/2 and count, per rig connection, the exact
# request streams that traveled on it — the only exact "how many requests per connection" source
# (the enrich() linked_requests is a time+path estimate that double-counts under concurrency).
# It decrypts solely to COUNT: no prompt, response, header value or path is ever stored, only
# integers. This breaks the module's usual "cleartext handshake only" rule, so it is opt-in.

PROMPT_MATCH_TOL = 15.0   # s: max gap when attributing a DB prompt to its nearest decrypted POST


def _tshark_bin():
    for c in ("tshark", "/opt/homebrew/bin/tshark",
              "/Applications/Wireshark.app/Contents/MacOS/tshark"):
        p = shutil.which(c) if "/" not in c else (c if os.path.exists(c) else None)
        if p:
            return p
    return None


def decrypt_counts(pcaps, keylog):
    """-> {conn_id: [http2_requests, processSession_posts, sorted[POST epoch times]]}.
    tcp.stream is per-file, so it is namespaced by file index before mapping to conn_id."""
    ts = _tshark_bin()
    if not ts:
        print("[wire] --decrypt: tshark not found (install Wireshark); skipping", file=sys.stderr)
        return {}
    if not os.path.exists(keylog):
        print(f"[wire] --decrypt: keylog {keylog} missing; skipping", file=sys.stderr)
        return {}
    out = {}
    for idx, pcap in enumerate(pcaps):
        if not os.path.exists(pcap):
            continue
        # pass 1: tcp.stream -> ClientHello random (first 8 bytes = conn_id), cleartext
        p1 = subprocess.run([ts, "-r", pcap, "-Y", "tls.handshake.type==1", "-T", "fields",
                             "-e", "tcp.stream", "-e", "tls.handshake.random"],
                            capture_output=True, text=True)
        s2cid = {}
        for line in p1.stdout.splitlines():
            a = line.split("\t")
            if len(a) >= 2 and a[0] and a[1]:
                s2cid[a[0]] = a[1].replace(":", "")[:16]
        # pass 2: decrypted HTTP/2 request headers (one row per request stream)
        p2 = subprocess.run([ts, "-r", pcap, "-o", f"tls.keylog_file:{keylog}",
                             "-Y", "http2.headers.method", "-T", "fields", "-e", "tcp.stream",
                             "-e", "http2.headers.method", "-e", "frame.time_epoch"],
                            capture_output=True, text=True)
        for line in p2.stdout.splitlines():
            a = line.split("\t")
            if not a or not a[0]:
                continue
            cid = s2cid.get(a[0])
            if not cid:
                continue
            rec = out.setdefault(cid, [0, 0, []])
            rec[0] += 1
            if len(a) > 1 and "POST" in a[1]:
                rec[1] += 1
                if len(a) > 2 and a[2]:
                    try:
                        rec[2].append(float(a[2]))
                    except ValueError:
                        pass
    for rec in out.values():
        rec[2].sort()
    return out


def apply_decrypt(rows, pcaps, keylog, db=DB_PATH):
    """Fill the STICKY decrypted columns on fresh build() rows (before merge/enrich).
    prompts_exact assigns each DB prompt to the connection holding the nearest POST in time,
    so it sums to the real prompt count instead of double-counting like linked_requests."""
    dc = decrypt_counts(pcaps, keylog)
    if not dc:
        return rows
    H = {h: i for i, h in enumerate(HEADER)}
    kh, kp, kx = STICKY
    for r in rows:
        cid = str(r[H["conn_id"]])
        if cid in dc:
            r[H[kh]], r[H[kp]] = dc[cid][0], dc[cid][1]
    # prompts_exact: nearest-POST attribution over the DB requests in the decrypted window
    posts = sorted((t, cid) for cid, v in dc.items() for t in v[2])
    tally = Counter()
    if posts and os.path.exists(db):
        times = [t for t, _ in posts]
        con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
        for (treq,) in con.execute("SELECT ts FROM requests WHERE ts BETWEEN ? AND ?",
                                   (times[0] - PROMPT_MATCH_TOL, times[-1] + PROMPT_MATCH_TOL)):
            j = bisect.bisect_left(times, treq)
            best = None
            for k in (j - 1, j):
                if 0 <= k < len(times):
                    d = abs(times[k] - treq)
                    if best is None or d < best[0]:
                        best = (d, posts[k][1])
            if best and best[0] <= PROMPT_MATCH_TOL:
                tally[best[1]] += 1
        con.close()
    for r in rows:
        cid = str(r[H["conn_id"]])
        if cid in dc:
            r[H[kx]] = tally.get(cid, 0)
    matched = sum(tally.values())
    print(f"[wire] --decrypt: {len(dc)} connections decrypted, "
          f"{sum(v[0] for v in dc.values())} HTTP/2 requests "
          f"({sum(v[1] for v in dc.values())} POST); {matched} prompts attributed")
    return rows


# ─── outputs ─────────────────────────────────────────────────────────────────

def load_env(path=".env"):
    if os.path.exists(path):
        for line in open(path):
            line = line.strip()
            if "=" in line and not line.startswith("#"):
                k, _, v = line.partition("=")
                os.environ.setdefault(k.strip(), v.strip())


def col_a1(n):
    s = ""
    while n > 0:
        n, r = divmod(n - 1, 26)
        s = chr(65 + r) + s
    return s


def _legacy_key(d):
    # Rows written before conn_id existed carry only a per-run index; match them on the
    # connection's start time (ms) + first hop + SNI, which is unique in practice.
    return (str(d.get("start_utc", "")), str(d.get("first_hop", "")), str(d.get("sni", "")))


def merge(old_header, old_rows, new_rows):
    """Accumulate: keep every previously recorded connection, refresh the ones seen again
    (bytes / linked request ids grow while a capture runs), append the new ones.
    Returns (rows in HEADER order sorted by start_utc, added, refreshed, kept)."""
    old = [dict(zip(old_header, list(r) + [""] * (len(old_header) - len(r))))
           for r in old_rows if any(str(c).strip() for c in r)]
    new = [dict(zip(HEADER, r)) for r in new_rows]
    ids = {str(d["conn_id"]) for d in new}
    legs = {_legacy_key(d) for d in new}
    # Carry STICKY (decrypted) columns forward onto the superseding new row when it brings none,
    # so re-running without --decrypt never erases counts an earlier --decrypt run computed.
    old_by_cid = {str(d.get("conn_id", "")): d for d in old if str(d.get("conn_id", "")).strip()}
    old_by_leg = {_legacy_key(d): d for d in old}
    for d in new:
        prev = old_by_cid.get(str(d.get("conn_id", ""))) or old_by_leg.get(_legacy_key(d))
        if prev:
            for k in STICKY:
                if not str(d.get(k, "")).strip() and str(prev.get(k, "")).strip():
                    d[k] = prev[k]
    kept = [d for d in old if not (str(d.get("conn_id", "")) in ids or _legacy_key(d) in legs)]
    refreshed = len(old) - len(kept)
    merged = sorted(kept + new, key=lambda d: str(d.get("start_utc", "")))
    return ([[d.get(h, "") for h in HEADER] for d in merged],
            len(new) - refreshed, refreshed, len(kept))


def read_csv(path):
    if not os.path.exists(path):
        return [], []
    with open(path, newline="") as f:
        data = list(csv.reader(f))
    return (data[0], data[1:]) if data else ([], [])


def write_sheet(rows, overwrite=False):
    from google.oauth2 import service_account
    from googleapiclient.discovery import build as gbuild

    sheet_id = os.environ.get("SIGNALS_SHEET_ID")
    if not sheet_id:
        sys.exit("SIGNALS_SHEET_ID not set (see .env / .env.example)")
    creds = service_account.Credentials.from_service_account_file(
        os.environ["GOOGLE_APPLICATION_CREDENTIALS"],
        scopes=["https://www.googleapis.com/auth/spreadsheets"])
    svc = gbuild("sheets", "v4", credentials=creds)
    ss = svc.spreadsheets()
    props = next((s["properties"] for s in ss.get(spreadsheetId=sheet_id).execute()["sheets"]
                  if s["properties"]["title"] == TAB), None)
    old_len = 0
    if props is not None and not overwrite:
        # Read what is there first; if this read fails we stop rather than overwrite history.
        vals = ss.values().get(spreadsheetId=sheet_id, range=TAB,
                               valueRenderOption="UNFORMATTED_VALUE").execute().get("values", [])
        old_len = len(vals)
        if vals:
            rows, added, refreshed, kept = merge(vals[0], vals[1:], rows)
            print(f"[wire] sheet: {added} new, {refreshed} refreshed, {kept} kept from earlier captures")
    rows = enrich(rows)
    need_rows, need_cols = len(rows) + 1, len(HEADER)
    if props is None:
        ss.batchUpdate(spreadsheetId=sheet_id, body={"requests": [{"addSheet": {"properties": {
            "title": TAB, "gridProperties": {"rowCount": max(1000, need_rows + 50),
                                             "columnCount": need_cols, "frozenRowCount": 1}}}}]}).execute()
        print(f"[wire] created tab {TAB!r}")
    else:
        g, grid = props["gridProperties"], {}
        if g["rowCount"] < need_rows:
            grid["rowCount"] = need_rows + 50
        if g["columnCount"] < need_cols:
            grid["columnCount"] = need_cols
        if grid:
            ss.batchUpdate(spreadsheetId=sheet_id, body={"requests": [{"updateSheetProperties": {
                "properties": {"sheetId": props["sheetId"], "gridProperties": grid},
                "fields": ",".join(f"gridProperties.{k}" for k in grid)}}]}).execute()
    if overwrite:
        ss.values().clear(spreadsheetId=sheet_id, range=TAB).execute()
    # Write the merged set first, then blank only rows beyond it (none unless the header
    # migration collapsed duplicates) — never clear-then-write, so a failed write loses nothing.
    ss.values().update(spreadsheetId=sheet_id, range=f"{TAB}!A1:{col_a1(need_cols)}{need_rows}",
                       valueInputOption="RAW", body={"values": [HEADER] + rows}).execute()
    if old_len > need_rows:
        ss.values().clear(spreadsheetId=sheet_id,
                          range=f"{TAB}!A{need_rows + 1}:{col_a1(need_cols)}{old_len}").execute()
    print(f"[wire] {TAB} now holds {len(rows)} connections")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--pcap", action="append", help="capture file (repeatable; default data/egress.pcap)")
    ap.add_argument("--keylog", default="data/tls-keys.log")
    ap.add_argument("--csv", default="data/wire_signals.csv")
    ap.add_argument("--dry-run", action="store_true", help="parse and summarize; write nothing")
    ap.add_argument("--overwrite", action="store_true",
                    help="replace the CSV/tab with this capture only (default: accumulate across captures)")
    ap.add_argument("--decrypt", action="store_true",
                    help="also decrypt HTTP/2 with the keylog (tshark) to fill exact per-connection "
                         "request/prompt counts; stores only counts, never content")
    args = ap.parse_args()
    load_env()
    pcaps = args.pcap or ["data/egress.pcap"]

    rows, stats = build(pcaps, args.keylog, DB_PATH)
    summarize(rows, stats)
    if args.decrypt:
        rows = apply_decrypt(rows, pcaps, args.keylog, DB_PATH)
    if args.dry_run:
        print("\n[wire] dry run: nothing written")
        return
    out = rows
    if not args.overwrite:
        old_header, old_rows = read_csv(args.csv)
        if old_header:
            out, added, refreshed, kept = merge(old_header, old_rows, rows)
            print(f"\n[wire] csv: {added} new, {refreshed} refreshed, {kept} kept from earlier captures")
    out = enrich(out)
    with open(args.csv, "w", newline="") as f:
        csv.writer(f).writerows([HEADER] + out)
    print(f"[wire] wrote {args.csv} ({len(out)} connections)")
    write_sheet(rows, overwrite=args.overwrite)


if __name__ == "__main__":
    main()
