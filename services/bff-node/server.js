// BFF: satu-satunya pintu REST untuk browser. Mengurus sesi, lalu meneruskan ke service Go lewat HTTP/JSON.
import express from 'express';
import { createHmac, scryptSync, timingSafeEqual } from 'node:crypto';
import { audit } from './audit.js';

const { JWT_SECRET, DEMO_PASSWORD, TRANSFER_URL, ACCOUNT_URL, NOTIFICATION_URL } = process.env;
if (!JWT_SECRET || JWT_SECRET.length < 32 || !DEMO_PASSWORD) throw new Error('JWT_SECRET (min. 32 karakter) dan DEMO_PASSWORD wajib diisi');

// ponytail: pengguna demo di memori; ganti dengan OIDC (mis. Keycloak) untuk pengguna sungguhan.
const passwordHash = scryptSync(DEMO_PASSWORD, JWT_SECRET, 32);
const USERS = {
  budi: { name: 'Budi Santoso', role: 'CUSTOMER', customer_id: 'C001' },
  siti: { name: 'Siti Rahayu', role: 'CUSTOMER', customer_id: 'C002' },
  dewi: { name: 'Dewi (Checker)', role: 'OFFICER', customer_id: '' },
  rudi: { name: 'Rudi (Supervisor)', role: 'OFFICER', customer_id: '' },
};
const SESSION_SECONDS = 30 * 60;

// Error dari service lain: {"error":{"code":"BIZ_...","message":"..."}} dengan status HTTP-nya.
const client = (base) => async (method, path, body) => {
  let res, out;
  try {
    res = await fetch(base + path, { method, headers: { 'Content-Type': 'application/json' }, body: body && JSON.stringify(body), signal: AbortSignal.timeout(8000) });
    out = await res.json();
  } catch (e) {
    throw Object.assign(new Error(`${method} ${base}${path}: ${e.cause?.message ?? e.message}`), { http: 503 });
  }
  if (res.ok) return out;
  // Status 5xx = gangguan: pesannya hanya untuk log.
  throw Object.assign(new Error(out.error?.message ?? `HTTP ${res.status}`), { http: out.error && res.status < 500 ? res.status : 503, auditCode: out.error?.code });
};
const transfer = client(TRANSFER_URL), account = client(ACCOUNT_URL), notification = client(NOTIFICATION_URL);

const b64 = (x) => Buffer.from(x).toString('base64url');
const sign = (s) => createHmac('sha256', JWT_SECRET).update(s).digest('base64url');
const issue = (claims) => {
  const body = `${b64('{"alg":"HS256","typ":"JWT"}')}.${b64(JSON.stringify(claims))}`;
  return `${body}.${sign(body)}`;
};
// Mengembalikan isi token bila tanda tangannya sah; masa berlaku diperiksa pemanggil.
const verify = (token = '') => {
  const [h, p, s] = token.split('.');
  if (!s) return null;
  const want = Buffer.from(sign(`${h}.${p}`)), got = Buffer.from(s);
  if (want.length !== got.length || !timingSafeEqual(want, got)) return null;
  return JSON.parse(Buffer.from(p, 'base64url'));
};

const app = express();
app.disable('x-powered-by');
app.set('trust proxy', true); // hanya NGINX yang bisa menjangkau service ini
app.use(express.json({ limit: '10kb' }));
app.use((_, res, next) => { res.set('Cache-Control', 'no-store'); next(); });

const sessionToken = (req) => /(?:^|;\s*)session=([^;]+)/.exec(req.headers.cookie ?? '')?.[1];
const cookie = (req, value, maxAge) =>
  `session=${value}; HttpOnly; SameSite=Strict; Path=/; Max-Age=${maxAge}${req.secure ? '; Secure' : ''}`;

app.get('/healthz', (_, res) => res.send('ok'));

app.post('/api/login', (req, res) => {
  const { username, password } = req.body ?? {};
  const user = Object.hasOwn(USERS, String(username)) ? USERS[username] : null;
  const ok = timingSafeEqual(scryptSync(String(password ?? ''), JWT_SECRET, 32), passwordHash);
  if (!user || !ok) {
    // Nama yang tidak terdaftar tidak dicatat: orang kadang mengetik kata sandi di kolom nama.
    audit(req, 'login', 'failure', { 'user.name': user ? username : '', 'user.role': user?.role ?? '', 'event.reason': user ? 'wrong_password' : 'unknown_user' });
    return res.status(401).json({ error: 'Nama pengguna atau kata sandi salah' });
  }
  const claims = { sub: username, ...user, exp: Math.floor(Date.now() / 1000) + SESSION_SECONDS };
  req.user = claims;
  audit(req, 'login', 'success');
  res.set('Set-Cookie', cookie(req, issue(claims), SESSION_SECONDS)).json(claims);
});
app.post('/api/logout', (req, res) => {
  req.user = verify(sessionToken(req));
  if (req.user) audit(req, 'logout', 'success');
  res.set('Set-Cookie', cookie(req, '', 0)).json({});
});

app.use('/api', (req, res, next) => {
  const token = sessionToken(req);
  req.user = verify(token);
  const why = !token ? 'no_session' : !req.user ? 'invalid_signature' : req.user.exp <= Date.now() / 1000 ? 'expired_session' : '';
  if (why) {
    // Halaman login selalu menanyakan /api/me tanpa sesi: itu wajar, bukan percobaan akses.
    if (token || req.path !== '/me') audit(req, 'access.denied', 'failure', { 'event.reason': why });
    return res.status(401).json({ error: 'Sesi berakhir, silakan masuk lagi' });
  }
  next();
});
app.get('/api/me', (req, res) => res.json(req.user));

app.use('/api', (req, res, next) => {
  if (req.user.role === 'CUSTOMER') return next();
  audit(req, 'access.denied', 'failure', { 'event.reason': 'wrong_role' });
  res.status(403).json({ error: 'Khusus nasabah' });
});

// Menjalankan aksi lalu mencatat hasilnya. onlyFailure untuk halaman yang dimuat ulang otomatis oleh browser.
const audited = (action, run, { status = 200, onlyFailure = false } = {}) => async (req, res) => {
  const text = (v) => String(v ?? '').slice(0, 64), b = req.body ?? {};
  const about = {
    ...(req.params.id && { 'transfer.id': text(req.params.id) }), ...(req.params.no && { 'account.number': text(req.params.no) }),
    ...(b.product && { 'transfer.channel': text(b.product), 'transfer.sender.account': text(b.src_account), 'transfer.recipient.bank': text(b.dst_bank),
      'transfer.recipient.account': text(b.dst_account), 'transfer.amount': Number(b.amount) || 0 }),
  };
  let out;
  try {
    out = await run(req);
  } catch (e) {
    const code = e.auditCode ?? 'TECH_BACKEND_UNAVAILABLE';
    audit(req, action, 'failure', { ...about, 'event.reason': e.message, 'error.code': code });
    throw e;
  }
  if (out.id) about['transfer.id'] = out.id;
  // OTP salah yang ketiga dijawab dengan transaksi yang dibatalkan, bukan dengan error.
  if (action === 'transfer.otp' && out.reason === 'OTP salah 3 kali') audit(req, action, 'failure', { ...about, 'event.reason': out.reason, 'error.code': 'BIZ_OTP_MAX_ATTEMPTS' });
  else if (!onlyFailure) audit(req, action, 'success', about);
  res.status(status).json(out);
};

const own = (req) => ({ customer_id: req.user.customer_id });
const transferBody = (req) => {
  const { product, src_account, dst_bank, dst_account, amount, note } = req.body ?? {};
  if (!Number.isSafeInteger(amount) || amount <= 0) throw Object.assign(new Error('Nominal harus bilangan bulat rupiah'), { http: 400, auditCode: 'BIZ_INVALID_AMOUNT' });
  return {
    ...own(req), initiator: req.user.sub, idempotency_key: req.get('Idempotency-Key') ?? '',
    product: String(product), src_account: String(src_account), dst_bank: String(dst_bank),
    dst_account: String(dst_account), amount, note: String(note ?? ''),
  };
};

const mine = (req) => `?customer_id=${encodeURIComponent(req.user.customer_id)}`;
const id = (req) => encodeURIComponent(req.params.id);
app.get('/api/accounts', async (req, res) => res.json(await account('GET', '/accounts' + mine(req))));
app.get('/api/accounts/:no/statement', audited('account.statement.view', async (req) => {
  const accounts = await account('GET', '/accounts' + mine(req));
  if (!accounts.some((a) => a.no === req.params.no)) throw Object.assign(new Error('Rekening tidak ditemukan'), { http: 404, auditCode: 'BIZ_ACCOUNT_NOT_OWNED' });
  return account('GET', `/accounts/${encodeURIComponent(req.params.no)}/statement`);
}));
app.post('/api/transfers/inquiry', audited('transfer.inquiry', (req) => transfer('POST', '/transfers/inquiry', transferBody(req))));
app.post('/api/transfers', audited('transfer.create', (req) => transfer('POST', '/transfers', transferBody(req)), { status: 201 }));
app.post('/api/transfers/:id/otp', audited('transfer.otp', (req) => transfer('POST', `/transfers/${id(req)}/otp`, { ...own(req), otp: String(req.body?.otp ?? '') })));
app.get('/api/transfers', async (req, res) => res.json(await transfer('GET', '/transfers' + mine(req))));
app.get('/api/transfers/:id', audited('transfer.view', (req) => transfer('GET', `/transfers/${id(req)}${mine(req)}`), { onlyFailure: true }));
app.get('/api/notifications', async (req, res) => res.json(await notification('GET', '/notifications' + mine(req))));

// Hanya pesan dari kode bisnis yang diteruskan; sisanya (alamat internal, dsb.) tetap di log.
app.use((err, req, res, _next) => {
  const code = err.http ?? (err.type?.startsWith('entity.') ? 400 : 503);
  if (code === 503) console.error(req.method, req.path, err.message);
  const msg = code === 503 ? 'Layanan sedang terganggu, coba beberapa saat lagi' : err.message;
  res.status(code).json({ error: msg[0].toUpperCase() + msg.slice(1) });
});

const server = app.listen(3000, () => console.log('bff siap di :3000'));
process.on('SIGTERM', () => server.close(() => process.exit(0)));
