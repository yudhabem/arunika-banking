"""Mesin fraud & AML: tanpa state, murni aturan. Fitur perilaku dihitung oleh orkestrator."""
from difflib import SequenceMatcher
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import signal
import sys
import threading
from types import SimpleNamespace

# Daftar sanksi fiktif untuk demo.
SANCTIONS = ["VIKTOR SANKSIONOV", "PT CANGKANG GELAP ABADI"]


def screen(r):
    """Mengembalikan (skor 0-100, keputusan, alasan)."""
    hits = []
    name = r.dst_name.upper()
    match = max(SequenceMatcher(None, name, s).ratio() for s in SANCTIONS)
    if match >= 0.97:
        return 100, "DENY", ["penerima ada di daftar sanksi"]
    if match >= 0.80:
        hits.append((60, f"nama penerima mirip daftar sanksi ({match:.0%})"))
    if 95_000_000 <= r.amount < 100_000_000:
        hits.append((55, "nominal tepat di bawah ambang persetujuan (indikasi structuring)"))
    if r.new_beneficiary and r.amount >= 50_000_000:
        hits.append((30, "nominal besar ke penerima baru"))
    if r.avg_amount and r.amount >= 10_000_000 and r.amount > 5 * r.avg_amount:
        hits.append((20, "jauh di atas rata-rata transaksi nasabah"))
    if r.recent_count >= 5:
        hits.append((20, f"{r.recent_count} transaksi lain dalam 10 menit"))
    if r.hour < 5:
        hits.append((10, "dilakukan dini hari"))
    # Pola perilaku hanya indikasi, setinggi apa pun skornya: manusia yang memutuskan, bukan mesin.
    score = min(99, sum(s for s, _ in hits))
    return score, "REVIEW" if score >= 50 else "ALLOW", [why for _, why in hits]


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"  # koneksi dipakai ulang
    disable_nagle_algorithm = True
    timeout = 30

    def reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        self.reply(200 if self.path == "/healthz" else 404, {})

    def do_POST(self):
        raw = self.rfile.read(min(int(self.headers.get("Content-Length") or 0), 65536))
        if self.path != "/screenings":
            return self.reply(404, {})
        try:
            r = json.loads(raw, object_hook=lambda d: SimpleNamespace(**d))
            score, decision, reasons = screen(r)
        except (ValueError, AttributeError, TypeError) as e:
            print(f"permintaan tidak valid: {e}", file=sys.stderr, flush=True)
            return self.reply(400, {"error": {"code": "TECH_FRAUD_INVALID_REQUEST", "message": "permintaan tidak valid"}})
        print(f"{r.txn_id} skor={score} {decision}", flush=True)
        self.reply(200, {"score": score, "decision": decision, "reasons": reasons})

    def log_message(self, *_):  # health check dan akses biasa tidak dicatat
        pass


def serve():
    server = ThreadingHTTPServer(("", 8080), Handler)
    signal.signal(signal.SIGTERM, lambda *_: threading.Thread(target=server.shutdown).start())
    print("fraud siap di :8080", flush=True)
    server.serve_forever()


def selfcheck():
    base = dict(dst_name="RINA WIJAYA", amount=1_000_000, new_beneficiary=True, avg_amount=0, recent_count=0, hour=10)
    decide = lambda **k: screen(SimpleNamespace(**{**base, **k}))[1]
    assert decide() == "ALLOW"
    assert decide(dst_name="viktor sanksionov") == "DENY"
    assert decide(dst_name="VICTOR SANKSIONOF") == "REVIEW"
    assert decide(amount=99_000_000, new_beneficiary=False) == "REVIEW"
    assert decide(amount=60_000_000) == "ALLOW"
    assert decide(amount=60_000_000, avg_amount=1_000_000) == "REVIEW"
    assert decide(amount=99_000_000, avg_amount=1_000_000, recent_count=9, hour=2) == "REVIEW"  # bukan DENY
    print("fraud selfcheck OK")


if __name__ == "__main__":
    selfcheck() if "--check" in sys.argv else serve()
