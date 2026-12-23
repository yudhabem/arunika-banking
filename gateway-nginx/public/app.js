const BANKS = { ARUNIKA: 'Bank Arunika (sesama)', SAMUDRA: 'Bank Samudra', MERAPI: 'Bank Merapi', BORNEO: 'Bank Borneo' };
const PRODUCTS = {
  ONUS: ['Pindah buku', 'Instan, tanpa biaya, sesama Arunika.'],
  BIFAST: ['BI-FAST', 'Instan, maks. Rp250 juta, biaya Rp2.500.'],
  SKN: ['SKN', 'Diselesaikan per batch kliring, biaya Rp2.900.'],
  RTGS: ['RTGS', 'Di atas Rp100 juta, final seketika, biaya Rp30.000.'],
};
const LABEL = {
  PENDING_OTP: 'Menunggu OTP', SCREENING: 'Pemeriksaan risiko', HOLDING: 'Menahan dana', PENDING_APPROVAL: 'Menunggu persetujuan',
  CAPTURING: 'Pembukuan', SUBMITTING: 'Kirim ke switch', AWAITING_SETTLEMENT: 'Menunggu settlement', SETTLING: 'Pelunasan',
  INVESTIGATION: 'Investigasi', RELEASING: 'Melepas dana', REVERSING: 'Membalik jurnal', COMPLETED: 'Berhasil', FAILED: 'Gagal',
  EXPIRED: 'Kedaluwarsa', REJECTED: 'Ditolak', REVERSED: 'Dana dikembalikan',
};
const SERVICE = { go: 'Go', java: 'Java', python: 'Python', dotnet: '.NET', php: 'PHP' };
const FINAL = new Set(['COMPLETED', 'FAILED', 'EXPIRED', 'REJECTED', 'REVERSED']);
const CASES = [
  ['Sesama Arunika', 'Satu jurnal, langsung selesai.', 'ONUS', 'ARUNIKA', '1002000018', 250000],
  ['BI-FAST lancar', 'Tahan dana, bukukan, kirim, lunasi.', 'BIFAST', 'SAMUDRA', '8800112245', 1500000],
  ['SKN per batch', 'Menunggu siklus kliring (tiap 20 detik).', 'SKN', 'MERAPI', '7700112245', 5000000],
  ['Ditolak bank tujuan', 'Jurnal balik, dana dan biaya kembali.', 'BIFAST', 'BORNEO', '6600112213', 750000],
  ['Switch timeout, uang sampai', 'Status ditanyakan dulu, tidak dikirim dua kali.', 'BIFAST', 'SAMUDRA', '8800112299', 800000],
  ['Pesan hilang di jalan', 'Dipastikan tidak sampai, lalu dikirim ulang.', 'BIFAST', 'SAMUDRA', '8800112298', 900000],
  ['Status buntu', 'Diserahkan ke petugas untuk investigasi.', 'BIFAST', 'MERAPI', '7700112297', 1100000],
  ['Butuh 1 petugas', 'Nominal mulai Rp100 juta.', 'RTGS', 'SAMUDRA', '8800112245', 150000000],
  ['Butuh 2 petugas', 'Nominal mulai Rp500 juta.', 'RTGS', 'MERAPI', '7700112245', 600000000],
  ['Pola structuring', 'Rp99 juta, persis di bawah ambang.', 'BIFAST', 'BORNEO', '6600112245', 99000000],
  ['Mirip daftar sanksi', 'Ditahan untuk ditinjau petugas.', 'BIFAST', 'BORNEO', '6600112267', 500000],
  ['Kena daftar sanksi', 'Langsung ditolak mesin fraud.', 'BIFAST', 'BORNEO', '6600112266', 500000],
];

const app = document.getElementById('app');
const S = { me: null, accounts: [], view: 'transfer', transfer: null, statement: null };

/** Membuat elemen; semua teks lewat text node, jadi data dari server tidak bisa menjadi HTML. */
function h(tag, props = {}, ...kids) {
  const el = Object.assign(document.createElement(tag), props);
  for (const [k, v] of Object.entries(props)) if (k.startsWith('aria-') || k === 'role') el.setAttribute(k, v);
  el.append(...kids.flat().filter((k) => k != null && k !== false));
  return el;
}
const rp = (n) => (n < 0 ? '−' : '') + 'Rp' + Math.abs(n).toLocaleString('id-ID');
const clock = (iso) => new Date(iso).toLocaleTimeString('id-ID', { hour12: false });
const stamp = (iso) => new Date(iso).toLocaleString('id-ID', { day: '2-digit', month: 'short', hour: '2-digit', minute: '2-digit' });
const pill = (s) => h('span', { className: `pill s-${s}` }, LABEL[s] ?? s);
const facts = (o) => h('dl', { className: 'facts' }, Object.entries(o).map(([k, v]) => h('div', {}, h('dt', {}, k), h('dd', {}, v))));
const table = (heads, rows) => h('div', { className: 'scroll' }, h('table', {},
  h('thead', {}, h('tr', {}, heads.map((t) => h('th', { className: t.startsWith('#') ? 'num' : '' }, t.replace('#', ''))))),
  h('tbody', {}, rows)));
// crypto.randomUUID tidak ada di http:// selain localhost; getRandomValues selalu ada.
const newKey = () => [...crypto.getRandomValues(new Uint8Array(16))].map((b) => b.toString(16).padStart(2, '0')).join('');

async function api(path, { body, headers, method = body ? 'POST' : 'GET' } = {}) {
  const res = await fetch('/api' + path, { method, headers: { 'Content-Type': 'application/json', ...headers }, body: body && JSON.stringify(body) });
  const data = await res.json().catch(() => ({ error: 'Layanan sedang terganggu, coba beberapa saat lagi' }));
  if (res.status === 401 && S.me) { S.me = null; render(); }
  if (!res.ok) throw new Error(data.error);
  return data;
}

/** Handler submit: cegah klik ganda dan tampilkan error di dekat formulirnya. */
const submit = (fn) => async (ev) => {
  ev.preventDefault();
  const form = ev.currentTarget, btn = form.querySelector('button:not([type=button])'), box = form.querySelector('[role=alert]');
  btn.disabled = true; box.hidden = true;
  try { await fn(form); } catch (e) { box.textContent = e.message; box.hidden = false; } finally { btn.disabled = false; }
};
const alertBox = () => h('p', { className: 'notice bad', role: 'alert', hidden: true });

// ───── masuk ─────
function loginView() {
  const user = h('input', { name: 'username', autocomplete: 'username', required: true });
  const pass = h('input', { name: 'password', type: 'password', autocomplete: 'current-password', required: true });
  const pick = (u, name, what) => h('button', { type: 'button', className: 'ghost', onclick: () => { user.value = u; pass.focus(); } }, name, h('small', {}, what));
  return h('main', { className: 'login' },
    h('span', { className: 'brand' }, 'Arunika'),
    h('form', { className: 'panel', onsubmit: submit(async () => {
      const me = await api('/login', { body: { username: user.value.trim(), password: pass.value } });
      if (me.role === 'OFFICER') { location.href = '/backoffice/'; return; }
      S.accounts = await api('/accounts'); inbox = [];
      Object.assign(S, { me, view: 'transfer', transfer: null, statement: null }); render(); tick();
    }) },
      h('label', {}, 'Nama pengguna', user), h('label', {}, 'Kata sandi', pass), alertBox(), h('button', {}, 'Masuk')),
    h('div', { className: 'users' }, pick('budi', 'budi', 'Nasabah, giro dan tabungan'), pick('siti', 'siti', 'Nasabah, tabungan'),
      pick('dewi', 'dewi', 'Petugas bank'), pick('rudi', 'rudi', 'Petugas bank')),
    h('p', { className: 'hint' }, 'Bank fiktif untuk demo. Kata sandi semua pengguna diatur lewat DEMO_PASSWORD, lihat README.'));
}

// ───── transfer ─────
function transferForm(fill) {
  const opt = (v, t) => h('option', { value: v }, t);
  const src = h('select', { name: 'src' }, S.accounts.map((a) => opt(a.no, `${a.no} · ${a.name}`)));
  const bank = h('select', {}, Object.entries(BANKS).map(([k, v]) => opt(k, v)));
  const product = h('select', {});
  const productHint = h('span', { className: 'hint' });
  const dst = h('input', { inputMode: 'numeric', pattern: '[0-9]{8,16}', title: '8 sampai 16 digit angka', required: true, autocomplete: 'off' });
  const amount = h('input', { inputMode: 'numeric', required: true, autocomplete: 'off', oninput: () => {
    const n = amount.value.replace(/\D/g, ''); amount.value = n && Number(n).toLocaleString('id-ID');
  } });
  const note = h('input', { maxLength: 60, autocomplete: 'off' });
  const syncHint = () => { productHint.textContent = PRODUCTS[product.value][1]; };
  const syncBank = () => {
    product.replaceChildren(...(bank.value === 'ARUNIKA' ? ['ONUS'] : ['BIFAST', 'SKN', 'RTGS']).map((k) => opt(k, PRODUCTS[k][0])));
    syncHint();
  };
  const set = ({ product: p, dst_bank, dst_account, amount: n, note: t = '', src_account }) => {
    bank.value = dst_bank; syncBank(); product.value = p; syncHint(); dst.value = dst_account; amount.value = n.toLocaleString('id-ID'); note.value = t;
    if (src_account) src.value = src_account;
  };
  bank.onchange = syncBank; product.onchange = syncHint; syncBank();
  if (fill) set(fill);

  const form = h('form', { onsubmit: submit(async () => {
    const req = { product: product.value, src_account: src.value, dst_bank: bank.value, dst_account: dst.value.trim(), amount: Number(amount.value.replace(/\D/g, '')), note: note.value.trim() };
    const quote = await api('/transfers/inquiry', { body: req });
    panel().replaceChildren(...confirmView(req, quote));
  }) },
    h('h1', {}, 'Transfer'),
    h('div', { className: 'fields' },
      h('label', { className: 'wide' }, 'Dari rekening', src),
      h('label', {}, 'Bank tujuan', bank), h('label', {}, 'Jalur', product, productHint),
      h('label', {}, 'Rekening tujuan', dst), h('label', {}, 'Nominal (Rp)', amount),
      h('label', { className: 'wide' }, 'Berita (opsional)', note)),
    alertBox(), h('button', {}, 'Cek penerima'));

  return [form, h('details', { open: true }, h('summary', {}, 'Skenario siap pakai'), h('ul', { className: 'cases' },
    CASES.map(([title, what, p, dst_bank, dst_account, n]) => h('li', {}, h('div', {}, title, h('small', {}, what)),
      h('button', { type: 'button', className: 'ghost', 'aria-label': `Isi formulir: ${title}`, onclick: () => { set({ product: p, dst_bank, dst_account, amount: n }); form.scrollIntoView({ block: 'nearest' }); form.querySelector('button').focus(); } }, 'Isi')))))];
}

function confirmView(req, quote) {
  const key = newKey(); // satu key per konfirmasi: klik ulang/refresh jaringan tidak membuat transaksi kedua
  return [h('form', { onsubmit: submit(async () => {
    S.transfer = await api('/transfers', { body: req, headers: { 'Idempotency-Key': key } });
    renderPanel(); tick();
  }) },
    h('h1', {}, 'Periksa sebelum mengirim'),
    facts({ Penerima: quote.dst_name, Rekening: `${BANKS[req.dst_bank]} ${req.dst_account}`, Jalur: PRODUCTS[req.product][0], Nominal: rp(req.amount), Biaya: rp(quote.fee), 'Total didebit': rp(quote.total), Berita: req.note || '-' }),
    quote.approvals_required > 0 && h('p', { className: 'notice' }, `Nominal ini butuh persetujuan ${quote.approvals_required} petugas bank sebelum dikirim.`),
    alertBox(),
    h('div', { className: 'row' }, h('button', {}, 'Kirim sekarang'), h('button', { type: 'button', className: 'ghost', onclick: () => panel().replaceChildren(...transferForm(req)) }, 'Ubah')))];
}

function trackView(t) {
  const last = t.events.length - 1;
  return [
    h('h1', {}, `${rp(t.amount)} ke ${t.dst_name}`),
    h('p', { 'aria-live': 'polite' }, pill(t.state), ' ', h('span', { className: 'muted' }, t.id)),
    t.state === 'PENDING_OTP' && otpForm(t),
    t.state === 'PENDING_APPROVAL' && h('p', { className: 'notice' }, `Persetujuan ${t.approvals_given} dari ${t.approvals_required}. Masuk sebagai dewi atau rudi di jendela privat untuk memutuskannya.`),
    t.state === 'INVESTIGATION' && h('p', { className: 'notice' }, 'Petugas bank sedang memeriksa transaksi ini. Dana aman di rekening titipan.'),
    h('ol', { className: 'track' }, t.events.map((e, i) => h('li', { className: i === last && !FINAL.has(t.state) ? 'live' : '' },
      h('span', { className: `svc ${e.service}` }, SERVICE[e.service] ?? e.service),
      h('div', {}, h('b', {}, e.title), h('p', {}, e.message)), h('time', {}, clock(e.at))))),
    h('div', { className: 'row' }, h('button', { className: FINAL.has(t.state) ? '' : 'ghost', onclick: () => { S.transfer = null; go('transfer'); } }, 'Transfer lagi')),
  ].filter(Boolean);
}

function otpForm(t) {
  const otp = h('input', { inputMode: 'numeric', maxLength: 6, pattern: '[0-9]{6}', title: '6 digit angka', required: true, autocomplete: 'one-time-code', 'aria-label': 'Kode OTP' });
  return h('form', { className: 'otp', onsubmit: submit(async () => {
    try { S.transfer = await api(`/transfers/${t.id}/otp`, { body: { otp: otp.value } }); renderPanel(); } finally { otp.value = ''; }
  }) }, h('p', {}, 'Masukkan kode OTP dari ponsel simulasi.'), alertBox(), h('div', { className: 'row' }, otp, h('button', {}, 'Konfirmasi')));
}

// ───── riwayat & mutasi ─────
async function historyView() {
  const list = await api('/transfers');
  if (!list.length) return [h('h1', {}, 'Riwayat'), h('p', { className: 'empty' }, 'Belum ada transfer. Mulai dari tab Transfer.')];
  return [h('h1', {}, 'Riwayat'), table(['Transaksi', 'Penerima', '#Nominal', 'Status'], list.map((t) => h('tr', {},
    h('td', {}, h('a', { href: '#', onclick: async (e) => { e.preventDefault(); S.transfer = await api(`/transfers/${t.id}`); go('transfer'); } }, t.id), h('small', {}, `${stamp(t.created_at)} · ${PRODUCTS[t.product][0]}`)),
    h('td', {}, t.dst_name, h('small', {}, `${t.dst_bank} ${t.dst_account}`)), h('td', { className: 'num' }, rp(t.amount)), h('td', {}, pill(t.state)))))];
}
async function statementView() {
  const no = S.statement ?? S.accounts[0].no;
  const lines = await api(`/accounts/${no}/statement`);
  return [h('h1', {}, 'Mutasi'), h('label', {}, 'Rekening', h('select', { onchange: (e) => { S.statement = e.target.value; renderPanel(); } },
    S.accounts.map((a) => h('option', { value: a.no, selected: a.no === no }, `${a.no} · ${a.name}`)))),
  table(['Waktu', 'Keterangan', '#Mutasi', '#Saldo'], lines.map((l) => h('tr', {}, h('td', {}, stamp(l.at)), h('td', {}, l.narrative, h('small', {}, l.txn_id)),
    h('td', { className: 'num' }, rp(l.amount)), h('td', { className: 'num' }, rp(l.balance_after)))))];
}

// ───── kerangka & pembaruan berkala ─────
const panel = () => document.getElementById('panel');
const go = (view) => { S.view = view; render(); };
async function renderPanel() {
  const view = S.view;
  try {
    const kids = view === 'history' ? await historyView() : view === 'statement' ? await statementView() : S.transfer ? trackView(S.transfer) : transferForm();
    if (view === S.view) panel()?.replaceChildren(...kids);
  } catch (e) { panel()?.replaceChildren(h('p', { className: 'notice bad', role: 'alert' }, e.message)); }
}
function renderAccounts() {
  document.getElementById('accounts')?.replaceChildren(...S.accounts.map((a) => h('button', { className: 'account', onclick: () => { S.statement = a.no; go('statement'); } },
    a.name, h('span', { className: 'money' }, rp(a.balance - a.held)), h('small', {}, a.no), a.held > 0 && h('small', { className: 'held' }, `${rp(a.held)} sedang ditahan`))));
}
function render() {
  if (!S.me) { app.replaceChildren(loginView()); return; }
  const tab = (v, t) => h('button', { role: 'tab', 'aria-selected': String(S.view === v), onclick: () => go(v) }, t);
  app.replaceChildren(
    h('header', { className: 'top' }, h('span', { className: 'brand' }, 'Arunika'), h('div', { className: 'who' }, S.me.name,
      h('button', { className: 'ghost', onclick: async () => { await api('/logout', { method: 'POST' }); S.me = null; S.transfer = null; render(); } }, 'Keluar'))),
    h('div', { className: 'shell' },
      h('aside', { id: 'accounts', className: 'accounts', 'aria-label': 'Rekening' }),
      h('main', {}, h('div', { className: 'tabs', role: 'tablist' }, tab('transfer', 'Transfer'), tab('history', 'Riwayat'), tab('statement', 'Mutasi')), h('section', { id: 'panel', className: 'panel' })),
      h('aside', { className: 'phone' }, h('h2', {}, 'Ponsel simulasi'), h('ol', { id: 'inbox', 'aria-live': 'polite' }))));
  renderAccounts(); renderPanel(); renderInbox();
}
let inbox = [];
function renderInbox() {
  document.getElementById('inbox')?.replaceChildren(...(inbox.length ? inbox.map((n) => {
    const otp = /^OTP (\d{6})(.*)$/s.exec(n.text);
    return h('li', {}, h('time', {}, clock(n.at)), otp ? ['OTP ', h('b', {}, otp[1]), otp[2]] : n.text);
  }) : [h('li', {}, 'Kode OTP dan pemberitahuan transaksi akan muncul di sini.')]));
}

/** Perbarui saldo, SMS, dan transaksi berjalan; sentuh DOM hanya bila datanya berubah agar isian tidak hilang. */
async function tick() {
  if (!S.me || document.hidden) return;
  try {
    const live = S.transfer && !FINAL.has(S.transfer.state) ? S.transfer.id : null;
    const [accounts, notes, t] = await Promise.all([api('/accounts'), api('/notifications'), live && api(`/transfers/${live}`)]);
    const changed = (a, b) => JSON.stringify(a) !== JSON.stringify(b);
    if (changed(accounts, S.accounts)) { S.accounts = accounts; renderAccounts(); }
    if (changed(notes, inbox)) { inbox = notes; renderInbox(); }
    if (t && S.transfer?.id === live && changed(t, S.transfer)) { S.transfer = t; if (S.view === 'transfer') renderPanel(); }
  } catch { /* percobaan berikutnya 1,5 detik lagi */ }
}

async function boot() {
  try {
    const me = await api('/me');
    if (me.role === 'OFFICER') { location.href = '/backoffice/'; return; }
    S.me = me;
    S.accounts = await api('/accounts');
  } catch { /* belum masuk */ }
  render(); tick();
  setInterval(tick, 1500);
}
boot();
