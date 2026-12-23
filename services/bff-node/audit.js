// Audit log untuk SIEM: siapa, dari mana, melakukan apa, dan hasilnya. Nama kolom mengikuti Elastic Common Schema.
// Kata sandi, OTP, dan cookie tidak pernah diteruskan ke sini. Back office (PHP) menulis ke file yang sama.
import { appendFileSync, readdirSync, renameSync, statSync, unlinkSync } from 'node:fs';
import { basename, dirname, join } from 'node:path';

const { AUDIT_FILE } = process.env;
const MAX_BYTES = 50 * 1024 * 1024, KEEP = 10; // sekitar 550 MB; penyimpanan jangka panjang adalah tugas SIEM

// Semua penulis membuka file berdasarkan nama di setiap baris, jadi aman diganti namanya kapan saja.
function rotate() {
  if ((statSync(AUDIT_FILE, { throwIfNoEntry: false })?.size ?? 0) < MAX_BYTES) return;
  renameSync(AUDIT_FILE, `${AUDIT_FILE}.${Date.now()}`);
  const old = readdirSync(dirname(AUDIT_FILE)).filter((f) => f.startsWith(`${basename(AUDIT_FILE)}.`)).sort();
  old.slice(0, -KEEP).forEach((f) => unlinkSync(join(dirname(AUDIT_FILE), f)));
}

export function audit(req, action, outcome, extra = {}) {
  const line = JSON.stringify({
    time: new Date().toISOString(), 'service.name': 'arunika-bff', 'event.kind': 'event', 'event.action': action, 'event.outcome': outcome,
    'user.name': req.user?.sub ?? '', 'user.role': req.user?.role ?? '', 'source.ip': req.ip,
    'http.request.method': req.method, 'url.path': req.originalUrl.split('?')[0].slice(0, 200), 'user_agent.original': (req.get('user-agent') ?? '').slice(0, 200), ...extra,
  });
  console.log(line);
  if (!AUDIT_FILE) return;
  try {
    rotate();
    appendFileSync(AUDIT_FILE, `${line}\n`, { mode: 0o600 });
  } catch (e) { console.error('audit gagal ditulis:', e.message); } // tetap ada di stdout
}
