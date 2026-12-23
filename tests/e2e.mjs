// Uji ujung-ke-ujung lewat NGINX. Jalankan pada data awal:
//   docker compose down -v && docker compose up -d --build && node tests/e2e.mjs
import assert from 'node:assert/strict';

const BASE = process.env.BASE ?? 'http://localhost:8080';
const PASSWORD = process.env.DEMO_PASSWORD ?? 'demo123';
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const GIRO = '1001000011', TABUNGAN = '1001000029', SITI = '1002000018';

async function login(username) {
  const res = await fetch(BASE + '/api/login', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ username, password: PASSWORD }) });
  assert.equal(res.status, 200, `login ${username}`);
  const cookie = res.headers.get('set-cookie').split(';')[0];
  return async (path, { body, key, form, expect } = {}) => {
    const r = await fetch(BASE + path, {
      method: body || form ? 'POST' : 'GET', redirect: 'manual',
      headers: { cookie, ...(body && { 'Content-Type': 'application/json' }), ...(key && { 'Idempotency-Key': key }) },
      body: form ? new URLSearchParams(form) : body && JSON.stringify(body),
    });
    const text = await r.text();
    if (expect) assert.equal(r.status, expect, `${path}: ${text}`);
    else assert.ok(r.status < 400, `${path} → ${r.status}: ${text}`);
    return r.headers.get('content-type')?.includes('json') ? JSON.parse(text) : text;
  };
}

const budi = await login('budi'), siti = await login('siti'), dewi = await login('dewi'), rudi = await login('rudi');
const available = async (who, no) => { const a = (await who('/api/accounts')).find((x) => x.no === no); return a.balance - a.held; };
const transfer = (product, dst_bank, dst_account, amount, src_account = GIRO) => ({ product, dst_bank, dst_account, amount, src_account, note: 'uji' });
const create = (req, key = crypto.randomUUID()) => budi('/api/transfers', { body: req, key });
async function otpFor(t) {
  for (let i = 0; i < 50; i++) { // dikirim lewat service notification: bisa terlambat sebentar, seperti SMS
    const sms = (await budi('/api/notifications')).filter((n) => n.kind === 'OTP' && Date.parse(n.at) >= Date.parse(t.created_at));
    const hit = sms.find((n) => n.text.includes(`(${t.dst_account})`) && n.text.includes(t.amount.toLocaleString('id-ID')));
    if (hit) return /OTP (\d{6})/.exec(hit.text)[1];
    await sleep(100);
  }
  assert.fail(`OTP ${t.id} tidak datang`);
}
const confirm = async (t) => budi(`/api/transfers/${t.id}/otp`, { body: { otp: await otpFor(t) } });
async function until(t, ...states) {
  for (let i = 0; i < 150; i++) {
    const now = await budi(`/api/transfers/${t.id}`);
    if (states.includes(now.state)) return now;
    if (['COMPLETED', 'FAILED', 'REJECTED', 'REVERSED', 'EXPIRED'].includes(now.state)) assert.fail(`${t.id} berakhir ${now.state} (${now.reason}), harusnya ${states}`);
    await sleep(300);
  }
  assert.fail(`${t.id} tidak mencapai ${states}`);
}
const start = async (...a) => { const t = await create(transfer(...a)); await confirm(t); return t; };
const decide = (who, t, act) => who(`/backoffice/?p=detail&id=${t.id}`, { form: { id: t.id, do: act, note: 'uji' } });
const path = (t) => t.events.map((e) => e.state);

const tests = {
  async 'sesama Arunika: debit = kredit'() {
    const [a, b] = [await available(budi, GIRO), await available(siti, SITI)];
    await until(await start('ONUS', 'ARUNIKA', SITI, 250_000), 'COMPLETED');
    assert.equal(await available(budi, GIRO), a - 250_000);
    assert.equal(await available(siti, SITI), b + 250_000);
  },
  async 'BI-FAST lancar, biaya ikut terdebit'() {
    const a = await available(budi, GIRO);
    const t = await until(await start('BIFAST', 'SAMUDRA', '8800112245', 1_500_000), 'COMPLETED');
    assert.deepEqual(path(t), ['PENDING_OTP', 'SCREENING', 'HOLDING', 'CAPTURING', 'SUBMITTING', 'SETTLING', 'COMPLETED']);
    assert.equal(await available(budi, GIRO), a - 1_502_500);
  },
  async 'SKN menunggu batch kliring'() {
    const t = await until(await start('SKN', 'MERAPI', '7700112245', 5_000_000), 'COMPLETED');
    assert.ok(path(t).includes('AWAITING_SETTLEMENT'));
  },
  async 'ditolak bank tujuan: dana dan biaya kembali utuh'() {
    const a = await available(budi, GIRO);
    const t = await until(await start('BIFAST', 'BORNEO', '6600112213', 750_000), 'REVERSED');
    assert.ok(path(t).includes('REVERSING'));
    assert.equal(await available(budi, GIRO), a);
  },
  async 'timeout tetapi uang sampai: tidak dikirim ulang'() {
    const t = await until(await start('BIFAST', 'SAMUDRA', '8800112299', 800_000), 'COMPLETED');
    assert.equal(path(t).filter((s) => s === 'SUBMITTING').length, 1);
  },
  async 'pesan hilang: dikirim ulang, didebit sekali'() {
    const a = await available(budi, GIRO);
    const t = await until(await start('BIFAST', 'SAMUDRA', '8800112298', 900_000), 'COMPLETED');
    assert.equal(path(t).filter((s) => s === 'SUBMITTING').length, 2);
    assert.equal(await available(budi, GIRO), a - 902_500);
  },
  async 'status buntu: rekonsiliasi menemukan selisih, petugas melunasi'() {
    const t = await until(await start('BIFAST', 'MERAPI', '7700112297', 1_100_000), 'INVESTIGATION');
    assert.match(await dewi('/backoffice/?p=recon'), /data-diff="1"/);
    await decide(dewi, t, 'settle');
    await until(t, 'COMPLETED');
    assert.match(await dewi('/backoffice/?p=recon'), /data-diff="0"/);
  },
  async 'RTGS 150 juta: satu petugas; penolakan melepas hold'() {
    const a = await available(budi, GIRO);
    const t = await until(await start('RTGS', 'SAMUDRA', '8800112245', 150_000_000), 'PENDING_APPROVAL');
    assert.equal(await available(budi, GIRO), a - 150_030_000, 'dana ditahan selama menunggu');
    await decide(rudi, t, 'reject');
    await until(t, 'REJECTED');
    assert.equal(await available(budi, GIRO), a);
  },
  async 'RTGS 600 juta: dua petugas berbeda, tidak bisa satu orang dua kali'() {
    const t = await until(await start('RTGS', 'MERAPI', '7700112245', 600_000_000), 'PENDING_APPROVAL');
    await decide(dewi, t, 'approve');
    assert.match(await decide(dewi, t, 'approve'), /sudah menyetujui/);
    assert.equal((await budi(`/api/transfers/${t.id}`)).state, 'PENDING_APPROVAL');
    await decide(rudi, t, 'approve');
    await until(t, 'COMPLETED');
  },
  async 'limit harian Rp1 miliar per rekening'() {
    const e = await budi('/api/transfers', { body: transfer('RTGS', 'MERAPI', '7700112245', 500_000_000), key: crypto.randomUUID(), expect: 422 });
    assert.match(e.error, /limit harian/);
  },
  async 'fraud: structuring dan mirip sanksi ditinjau, sanksi ditolak'() {
    for (const [acc, amount] of [['6600112245', 99_000_000], ['6600112267', 500_000]]) {
      const t = await until(await start('BIFAST', 'BORNEO', acc, amount), 'PENDING_APPROVAL');
      await decide(dewi, t, 'reject');
      await until(t, 'REJECTED');
    }
    const t = await until(await start('BIFAST', 'BORNEO', '6600112266', 500_000), 'FAILED');
    assert.ok(!path(t).includes('HOLDING'), 'dana tidak pernah disentuh');
  },
  async 'idempotensi: 8 kiriman paralel = 1 transaksi'() {
    const req = transfer('ONUS', 'ARUNIKA', SITI, 11_111), key = crypto.randomUUID();
    const ids = new Set((await Promise.all(Array.from({ length: 8 }, () => create(req, key)))).map((t) => t.id));
    assert.equal(ids.size, 1);
    await budi('/api/transfers', { body: { ...req, amount: 22_222 }, key, expect: 409 });
  },
  async 'dua transfer berebut saldo: hanya satu yang lolos'() {
    const ts = await Promise.all([60_000_000, 60_000_001].map((n) => create(transfer('ONUS', 'ARUNIKA', SITI, n, TABUNGAN))));
    await Promise.all(ts.map(confirm));
    const done = await Promise.all(ts.map((t) => until(t, 'PENDING_APPROVAL', 'COMPLETED', 'FAILED')));
    assert.equal(done.filter((t) => t.state === 'FAILED').length, 1);
    assert.ok((await available(budi, TABUNGAN)) >= 0);
    for (const t of done) if (t.state === 'PENDING_APPROVAL') { await decide(rudi, t, 'approve'); await until(t, 'COMPLETED'); }
  },
  async 'OTP salah 3 kali membatalkan transaksi'() {
    const t = await create(transfer('ONUS', 'ARUNIKA', SITI, 33_333));
    const wrong = (await otpFor(t)) === '000000' ? '000001' : '000000';
    for (let i = 0; i < 2; i++) await budi(`/api/transfers/${t.id}/otp`, { body: { otp: wrong }, expect: 400 });
    assert.equal((await budi(`/api/transfers/${t.id}/otp`, { body: { otp: wrong } })).state, 'FAILED');
    await budi(`/api/transfers/${t.id}/otp`, { body: { otp: await otpFor(t) }, expect: 422 });
  },
  async 'otorisasi: data orang lain dan back office tertutup'() {
    const [t] = await budi('/api/transfers');
    await siti(`/api/transfers/${t.id}`, { expect: 404 });
    await siti(`/api/accounts/${GIRO}/statement`, { expect: 404 });
    await siti('/api/transfers/inquiry', { body: transfer('ONUS', 'ARUNIKA', TABUNGAN, 50_000, GIRO), expect: 403 });
    await budi('/backoffice/?p=all', { expect: 302 });
    await dewi('/api/accounts', { expect: 403 });
    assert.equal((await fetch(BASE + '/api/accounts')).status, 401);
    const [h, p, s] = (await login('budi'), 'e30.e30.AAAA').split('.');
    assert.equal((await fetch(BASE + '/api/me', { headers: { cookie: `session=${h}.${p}.${s}` } })).status, 401);
  },
  async 'validasi: nominal, rekening beku, rekening tidak ada'() {
    const bad = (req, expect) => budi('/api/transfers/inquiry', { body: req, expect });
    await bad(transfer('BIFAST', 'SAMUDRA', '8800112245', 250_000_001), 400);
    await bad(transfer('ONUS', 'ARUNIKA', SITI, -5), 400);
    await bad(transfer('ONUS', 'ARUNIKA', SITI, 10_000.5), 400);
    await bad(transfer('ONUS', 'ARUNIKA', 'GL-1010', 10_000), 404);
    await bad(transfer('ONUS', 'ARUNIKA', '1003000015', 10_000), 422);
    await bad(transfer('BIFAST', 'SAMUDRA', '8800112200', 10_000), 404);
  },
  async 'neraca akhir seimbang dan rekonsiliasi bersih'() {
    assert.match(await dewi('/backoffice/?p=ledger'), /data-sum="0"/);
    assert.match(await dewi('/backoffice/?p=recon'), /data-diff="0"/);
  },
};

let failed = 0;
for (const [name, fn] of Object.entries(tests)) {
  const t0 = Date.now();
  try { await fn(); console.log(`ok    ${name} (${((Date.now() - t0) / 1000).toFixed(1)}s)`); }
  catch (e) { failed++; console.log(`GAGAL ${name}\n      ${e.message}`); }
}
console.log(failed ? `${failed} gagal` : 'Semua lulus');
process.exit(failed ? 1 : 0);
