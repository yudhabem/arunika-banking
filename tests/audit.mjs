// Memastikan setiap kejadian keamanan masuk audit log dengan pelaku, IP, dan hasil yang benar, tanpa rahasia.
// Pemakaian: node tests/audit.mjs   (aplikasi berjalan lewat docker compose di folder ini)
import assert from 'node:assert/strict';
import { execSync } from 'node:child_process';

const BASE = process.env.BASE ?? 'http://localhost:8080', PASS = process.env.DEMO_PASSWORD ?? 'demo123', WRONG = 'rahasia-salah-9x';
const since = new Date().toISOString(), secrets = [PASS, WRONG];
const http = (path, { cookie = '', json, form, key } = {}) => fetch(BASE + path, { redirect: 'manual', method: json || form ? 'POST' : 'GET',
  headers: { cookie, ...(json && { 'Content-Type': 'application/json' }), ...(key && { 'Idempotency-Key': key }) }, body: json ? JSON.stringify(json) : form && new URLSearchParams(form) });
const login = async (username, password = PASS) => (await http('/api/login', { json: { username, password } })).headers.get('set-cookie')?.split(';')[0];
const transfer = async (cookie, body) => (await http('/api/transfers', { cookie, key: crypto.randomUUID(), json: { product: 'BIFAST', src_account: '1001000011', dst_bank: 'SAMUDRA', dst_account: '8800112245', amount: 15000, note: '', ...body } })).json();
const otp = async (cookie, t) => { // dikirim lewat service notification: bisa terlambat sebentar, seperti SMS
  for (let i = 0; i < 50; i++) {
    const sms = (await (await http('/api/notifications', { cookie })).json()).find((n) => n.kind === 'OTP' && Date.parse(n.at) >= Date.parse(t.created_at));
    if (sms) { const c = /OTP (\d{6})/.exec(sms.text)[1]; secrets.push(c); return c; }
    await new Promise((r) => setTimeout(r, 100));
  }
  assert.fail('OTP tidak datang');
};

assert.equal(await login('budi', WRONG), undefined);
assert.equal(await login(WRONG), undefined);                                   // kata sandi terketik di kolom nama
const budi = await login('budi'), dewi = await login('dewi');
secrets.push(budi.slice(8), dewi.slice(8));
await http('/api/accounts');                                                   // tanpa sesi
await http('/api/accounts', { cookie: `${budi.slice(0, -4)}AAAA` });            // tanda tangan dipalsukan
await http('/api/accounts', { cookie: dewi });                                 // petugas membuka menu nasabah
await http('/backoffice/', { cookie: budi });                                  // nasabah membuka back office
await http('/api/accounts/1002000018/statement', { cookie: budi });            // rekening orang lain
await transfer(budi, { src_account: '1002000018' });
const t = await transfer(budi), code = await otp(budi, t);
const bad = code === '111111' ? '222222' : '111111';
for (let i = 0; i < 3; i++) await http(`/api/transfers/${t.id}/otp`, { cookie: budi, json: { otp: bad } });
const big = await transfer(budi, { product: 'RTGS', amount: 150_000_000 });
await http(`/api/transfers/${big.id}/otp`, { cookie: budi, json: { otp: await otp(budi, big) } });
for (let i = 0; i < 40 && (await (await http(`/api/transfers/${big.id}`, { cookie: budi })).json()).state !== 'PENDING_APPROVAL'; i++) await new Promise((r) => setTimeout(r, 300));
await http(`/backoffice/?p=detail&id=${big.id}`, { cookie: dewi });
await http('/backoffice/', { cookie: dewi, form: { id: big.id, do: 'reject', note: 'uji audit' } });
await http('/backoffice/', { cookie: dewi, form: { id: 'TRXTIDAKADA', do: 'approve' } });
await http('/api/logout', { cookie: budi, json: {} });
await new Promise((r) => setTimeout(r, 1000));

const raw = execSync(`docker compose logs --no-log-prefix --since ${since} bff backoffice`, { maxBuffer: 1e8 }).toString();
const lines = raw.split('\n').filter((l) => l.startsWith('{')).map((l) => JSON.parse(l));
for (const l of lines) for (const k of ['time', 'event.action', 'event.outcome', 'source.ip', 'url.path']) assert.ok(l[k], `${k} kosong: ${JSON.stringify(l)}`);
for (const s of secrets) assert.ok(!raw.includes(s), 'rahasia bocor ke audit log');
const want = [
  ['login', 'failure', 'budi', { 'event.reason': 'wrong_password' }], ['login', 'failure', '', { 'event.reason': 'unknown_user' }],
  ['login', 'success', 'budi'], ['login', 'success', 'dewi', { 'user.role': 'OFFICER' }], ['logout', 'success', 'budi'],
  ['access.denied', 'failure', '', { 'event.reason': 'no_session' }], ['access.denied', 'failure', '', { 'event.reason': 'invalid_signature' }],
  ['access.denied', 'failure', 'dewi', { 'event.reason': 'wrong_role', 'url.path': '/api/accounts' }],
  ['access.denied', 'failure', 'budi', { 'event.reason': 'wrong_role', 'service.name': 'arunika-backoffice' }],
  ['account.statement.view', 'failure', 'budi', { 'account.number': '1002000018', 'error.code': 'BIZ_ACCOUNT_NOT_OWNED' }],
  ['transfer.create', 'failure', 'budi', { 'transfer.sender.account': '1002000018', 'error.code': 'BIZ_ACCOUNT_NOT_OWNED' }],
  ['transfer.create', 'success', 'budi', { 'transfer.id': t.id, 'transfer.amount': 15000 }],
  ['transfer.otp', 'failure', 'budi', { 'transfer.id': t.id, 'error.code': 'BIZ_OTP_INVALID' }],
  ['transfer.otp', 'failure', 'budi', { 'transfer.id': t.id, 'error.code': 'BIZ_OTP_MAX_ATTEMPTS' }],
  ['transfer.otp', 'success', 'budi', { 'transfer.id': big.id }], ['transfer.view', 'success', 'dewi', { 'transfer.id': big.id }],
  ['transfer.reject', 'success', 'dewi', { 'transfer.id': big.id }],
  ['transfer.approve', 'failure', 'dewi', { 'transfer.id': 'TRXTIDAKADA', 'error.code': 'BIZ_TRANSFER_NOT_FOUND' }],
];
for (const [action, outcome, user, extra = {}] of want) {
  const w = { 'event.action': action, 'event.outcome': outcome, 'user.name': user, ...extra };
  assert.ok(lines.some((l) => Object.entries(w).every(([k, v]) => l[k] === v)), `tidak tercatat: ${JSON.stringify(w)}`);
}
console.log(`Semua lulus: ${want.length} jenis kejadian, ${lines.length} baris audit`);
