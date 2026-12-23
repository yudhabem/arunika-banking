// Menampilkan file log dari destination File Bindplane (OTLP JSON), satu log per baris.
// Pemakaian: ssh root@IP-VM cat /var/log/arunika/transaksi.json | node deploy/baca-log.mjs
import { createInterface } from 'node:readline';
const val = (v) => Object.values(v ?? {})[0] ?? '';
const attrs = (l) => Object.fromEntries((l ?? []).map((a) => [a.key, val(a.value)]));
let n = 0;
for await (const line of createInterface({ input: process.stdin })) {
  if (!line.trim()) continue;
  let batch;
  try { batch = JSON.parse(line); } catch { console.error('(satu baris belum lengkap, dilewati)'); continue; }
  for (const l of (batch.resourceLogs ?? []).flatMap((r) => r.scopeLogs.flatMap((s) => s.logRecords))) {
    const a = attrs(l.attributes), t = (k) => a['transfer.' + k] ?? '-';
    console.log([new Date(Number(l.timeUnixNano ?? l.observedTimeUnixNano) / 1e6).toLocaleString('id-ID'), l.severityText, t('state'), t('channel'),
      `Rp${Number(a['transfer.amount'] ?? 0).toLocaleString('id-ID')}`, `${t('sender.name')} (${t('sender.account')})`,
      `-> ${t('recipient.name')} (${t('recipient.bank')} ${t('recipient.account')})`, val(l.body)].join(' | '));
    n++;
  }
}
console.log(`${n} log`);
