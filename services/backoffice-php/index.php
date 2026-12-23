<?php
// Back office: persetujuan (maker-checker), investigasi, neraca, rekonsiliasi. Semua data lewat HTTP/JSON.
declare(strict_types=1);

date_default_timezone_set('Asia/Jakarta');

final class ApiError extends DomainException { public string $errorCode = ''; }
/** Memanggil service lain: TRANSFER, LEDGER, atau SWITCH. Error-nya {"error":{"code":"BIZ_...","message":"..."}}. */
function api(string $service, string $path, ?array $body = null): array {
    $c = curl_init(getenv($service . '_URL') . $path);
    curl_setopt_array($c, [CURLOPT_RETURNTRANSFER => true, CURLOPT_CONNECTTIMEOUT => 2, CURLOPT_TIMEOUT => 8, CURLOPT_PROXY => '', CURLOPT_HTTPHEADER => ['Content-Type: application/json']]);
    if ($body !== null) curl_setopt($c, CURLOPT_POSTFIELDS, json_encode($body, JSON_THROW_ON_ERROR | JSON_INVALID_UTF8_SUBSTITUTE));
    $raw = curl_exec($c);
    $status = curl_getinfo($c, CURLINFO_RESPONSE_CODE);
    $out = is_string($raw) ? json_decode($raw, true) : null;
    if ($status === 200 && is_array($out)) return $out;
    $x = new ApiError($out['error']['message'] ?? "$service: " . (curl_error($c) ?: "HTTP $status"), isset($out['error']) ? $status : 503);
    $x->errorCode = $out['error']['code'] ?? 'TECH_BACKEND_UNAVAILABLE';
    throw $x;
}

/** Isi token bila tanda tangannya sah; masa berlaku dan peran diperiksa pemanggil. */
function claims(): ?array {
    [$h, $p, $s] = explode('.', $_COOKIE['session'] ?? '') + ['', '', ''];
    $b64 = fn(string $x) => rtrim(strtr(base64_encode($x), '+/', '-_'), '=');
    if (!hash_equals($b64(hash_hmac('sha256', "$h.$p", (string) getenv('JWT_SECRET'), true)), $s)) return null;
    return json_decode(base64_decode(strtr($p, '-_', '+/')), true);
}
/** Audit log untuk SIEM, satu file dan satu format dengan services/bff-node/audit.js (yang juga merotasinya). */
function audit(string $action, string $outcome, array $extra = []): void {
    global $me;
    $cut = fn(string $s) => mb_substr($s, 0, 200);
    $line = json_encode(['time' => (new DateTimeImmutable('now', new DateTimeZone('UTC')))->format('Y-m-d\TH:i:s.v\Z'), 'service.name' => 'arunika-backoffice',
        'event.kind' => 'event', 'event.action' => $action, 'event.outcome' => $outcome, 'user.name' => $me['sub'] ?? '', 'user.role' => $me['role'] ?? '',
        'source.ip' => $_SERVER['REMOTE_ADDR'] ?? '', 'http.request.method' => $_SERVER['REQUEST_METHOD'], 'url.path' => $cut(explode('?', $_SERVER['REQUEST_URI'])[0]),
        'user_agent.original' => $cut($_SERVER['HTTP_USER_AGENT'] ?? '')] + $extra, JSON_UNESCAPED_SLASHES | JSON_UNESCAPED_UNICODE | JSON_INVALID_UTF8_SUBSTITUTE) . "\n";
    file_put_contents('php://stderr', $line);
    umask(0077);
    if ($file = getenv('AUDIT_FILE')) file_put_contents($file, $line, FILE_APPEND); // gagal tulis: PHP mencatat peringatan, barisnya tetap ada di stderr
}
function e(mixed $s): string { return htmlspecialchars((string) $s, ENT_QUOTES); }
function rp(int|string $n): string { return ((int) $n < 0 ? '−' : '') . 'Rp' . number_format(abs((int) $n), 0, ',', '.'); }
function jam(string $iso): string { return date('d/m H:i:s', (int) strtotime($iso)); }
const LABEL = ['PENDING_OTP' => 'Menunggu OTP', 'SCREENING' => 'Pemeriksaan risiko', 'HOLDING' => 'Menahan dana', 'PENDING_APPROVAL' => 'Menunggu persetujuan',
    'CAPTURING' => 'Pembukuan', 'SUBMITTING' => 'Kirim ke switch', 'AWAITING_SETTLEMENT' => 'Menunggu settlement', 'SETTLING' => 'Pelunasan', 'INVESTIGATION' => 'Investigasi',
    'RELEASING' => 'Melepas dana', 'REVERSING' => 'Membalik jurnal', 'COMPLETED' => 'Berhasil', 'FAILED' => 'Gagal', 'EXPIRED' => 'Kedaluwarsa', 'REJECTED' => 'Ditolak', 'REVERSED' => 'Dana dikembalikan'];
const SERVICE = ['go' => 'Go', 'java' => 'Java', 'python' => 'Python', 'dotnet' => '.NET', 'php' => 'PHP'];
function pill(string $s): string { return '<span class="pill s-' . e($s) . '">' . e(LABEL[$s] ?? $s) . '</span>'; }

$me = claims();
$denied = match (true) {
    empty($_COOKIE['session']) => 'no_session',
    !$me => 'invalid_signature',
    $me['exp'] <= time() => 'expired_session',
    $me['role'] !== 'OFFICER' => 'wrong_role',
    default => '',
};
if ($denied) { audit('access.denied', 'failure', ['event.reason' => $denied]); header('Location: /'); exit; }

$flash = '';
if ($_SERVER['REQUEST_METHOD'] === 'POST') { // cookie SameSite=Strict: form dari situs lain tidak membawa sesi
    $id = (string) ($_POST['id'] ?? '');
    $do = (string) ($_POST['do'] ?? '');
    $about = ['transfer.id' => mb_substr($id, 0, 64)];
    try {
        $action = ['approve' => 'approval', 'reject' => 'approval', 'settle' => 'resolution', 'reverse' => 'resolution'][$do] ?? throw new DomainException('Aksi tidak dikenal');
        api('TRANSFER', '/transfers/' . rawurlencode($id) . "/$action", ['officer' => $me['sub'], 'accept' => in_array($do, ['approve', 'settle'], true), 'note' => mb_substr(trim((string) ($_POST['note'] ?? '')), 0, 200)]);
        audit("transfer.$do", 'success', $about);
        header('Location: ?p=detail&id=' . urlencode($id), true, 303);
        exit;
    } catch (DomainException $x) {
        $flash = $x->getMessage();
        audit(isset($action) ? "transfer.$do" : 'transfer.unknown_action', 'failure', $about + ['event.reason' => $flash, 'error.code' => $x->errorCode ?? 'BIZ_UNKNOWN_ACTION']);
    }
}

$page = (string) ($_GET['p'] ?? 'approval');
$menu = ['approval' => 'Persetujuan', 'investigation' => 'Investigasi', 'all' => 'Semua transaksi', 'ledger' => 'Neraca', 'recon' => 'Rekonsiliasi'];

function table(array $rows, string $empty): void {
    $html = '';
    foreach ($rows as $t) {
        $html .= '<tr><td><a href="?p=detail&amp;id=' . e(urlencode($t['id'])) . '">' . e($t['id']) . '</a><small>' . e(jam($t['created_at'])) . '</small></td><td>'
            . e($t['product']) . '</td><td>' . e($t['src_account']) . '<small>' . e($t['initiator']) . '</small></td><td>' . e($t['dst_name']) . '<small>' . e($t['dst_bank'] . ' ' . $t['dst_account'])
            . '</small></td><td class="num">' . rp($t['amount']) . '</td><td class="num">' . e($t['risk_score']) . '</td><td>' . pill($t['state']) . '</td></tr>';
    }
    echo $html ? '<div class="scroll"><table><thead><tr><th>Transaksi</th><th>Jalur</th><th>Dari</th><th>Penerima</th><th class="num">Nominal</th><th class="num">Risiko</th><th>Status</th></tr></thead><tbody>' . $html . '</tbody></table></div>'
        : '<p class="empty">' . e($empty) . '</p>';
}

function transfers(string $state): array { return api('TRANSFER', '/transfers?officer=true&state=' . $state); }

function detail(string $id): void {
    $t = api('TRANSFER', '/transfers/' . rawurlencode($id) . '?officer=true');
    echo '<h1>' . rp($t['amount']) . ' ke ' . e($t['dst_name']) . '</h1><p>' . pill($t['state']) . ' <span class="muted">' . e($t['id']) . '</span></p>';
    echo '<dl class="facts">';
    foreach (['Jalur' => $t['product'], 'Dari' => $t['src_account'] . ' (' . $t['initiator'] . ')', 'Ke' => $t['dst_bank'] . ' ' . $t['dst_account'], 'Biaya' => rp($t['fee']), 'Berita' => $t['note'] ?: '-',
        'Skor risiko' => $t['risk_score'] . ($t['risk_reasons'] ? ': ' . $t['risk_reasons'] : ''), 'Persetujuan' => $t['approvals_given'] . ' dari ' . $t['approvals_required']] as $k => $v) echo '<div><dt>' . e($k) . '</dt><dd>' . e($v) . '</dd></div>';
    echo '</dl>';
    $forms = ['PENDING_APPROVAL' => ['approve' => 'Setujui', 'reject' => 'Tolak'], 'INVESTIGATION' => ['settle' => 'Dana sudah diterima, lunasi', 'reverse' => 'Kembalikan dana ke nasabah']];
    if ($f = $forms[$t['state']] ?? null) {
        if ($t['state'] === 'INVESTIGATION') echo '<p class="notice">Switch tidak bisa memastikan status transaksi ini. Cocokkan dulu dengan laporan bank sentral di <a href="?p=recon">Rekonsiliasi</a> sebelum memutuskan.</p>';
        echo '<form method="post" class="decide"><input type="hidden" name="id" value="' . e($id) . '"><label>Catatan <input name="note" maxlength="200" autocomplete="off"></label>';
        foreach ($f as $do => $label) echo '<button name="do" value="' . $do . '"' . (in_array($do, ['reject', 'reverse'], true) ? ' class="ghost"' : '') . '>' . e($label) . '</button>';
        echo '</form>';
    }
    echo '<h2>Perjalanan transaksi</h2><ol class="track">';
    foreach ($t['events'] as $ev) echo '<li class="s-' . e($ev['state']) . '"><span class="svc ' . e($ev['service']) . '">' . e(SERVICE[$ev['service']] ?? '') . '</span><div><b>' . e($ev['title']) . '</b><p>' . e($ev['message']) . '</p></div><time>' . e(date('H:i:s', (int) strtotime($ev['at']))) . '</time></li>';
    echo '</ol><h2>Jurnal</h2>';
    $rows = '';
    foreach (api('LEDGER', '/journals?txn_id=' . urlencode($id)) as $j)
        foreach ($j['entries'] as $en) $rows .= '<tr><td>' . e($j['kind']) . '</td><td>' . e($en['account']) . '</td><td class="num">' . ($en['amount'] < 0 ? rp(-$en['amount']) : '') . '</td><td class="num">' . ($en['amount'] > 0 ? rp($en['amount']) : '') . '</td></tr>';
    echo $rows ? '<div class="scroll"><table><thead><tr><th>Jurnal</th><th>Rekening</th><th class="num">Debit</th><th class="num">Kredit</th></tr></thead><tbody>' . $rows . '</tbody></table></div>' : '<p class="empty">Belum ada uang yang berpindah.</p>';
}

function ledger(): void {
    echo '<h1>Neraca</h1><p class="muted">Nasabah dan akun internal bank. Total seluruh saldo wajib nol.</p><div class="scroll"><table><thead><tr><th>Rekening</th><th>Nama</th><th class="num">Debit</th><th class="num">Kredit</th><th class="num">Ditahan</th></tr></thead><tbody>';
    $sum = 0;
    foreach (api('LEDGER', '/accounts') as $a) {
        $b = (int) $a['balance'];
        $sum += $b;
        echo '<tr><td>' . e($a['no']) . '</td><td>' . e($a['name']) . ($a['status'] === 'FROZEN' ? ' <span class="pill s-FAILED">Diblokir</span>' : '') . '</td><td class="num">' . ($b < 0 ? rp(-$b) : '') . '</td><td class="num">' . ($b >= 0 ? rp($b) : '') . '</td><td class="num">' . ($a['held'] ? rp($a['held']) : '') . '</td></tr>';
    }
    echo '</tbody></table></div><p class="verdict ' . ($sum === 0 ? 'ok' : 'bad') . '" data-sum="' . $sum . '">' . ($sum === 0 ? 'Seimbang. Selisih Rp0.' : 'TIDAK SEIMBANG, selisih ' . rp($sum)) . '</p>';
}

function recon(): void {
    $date = preg_match('/^\d{4}-\d\d-\d\d$/', $_GET['date'] ?? '') ? $_GET['date'] : date('Y-m-d');
    $rows = [];
    foreach (api('LEDGER', "/journals?kind=SETTLE&date=$date") as $j)
        foreach ($j['entries'] as $en) if ($en['amount'] > 0) $rows[$j['txn_id']]['ledger'] = (int) $en['amount'];
    foreach (api('SWITCH', "/settlements?date=$date") as $s)
        $rows[$s['txn_id']] = ($rows[$s['txn_id']] ?? []) + ['switch' => (int) $s['amount'], 'ref' => $s['reference']];
    $diff = array_filter($rows, fn($r) => ($r['ledger'] ?? null) !== ($r['switch'] ?? null));
    echo '<h1>Rekonsiliasi</h1><p class="muted">Jurnal pelunasan di ledger (Java) dicocokkan dengan laporan settlement switch (.NET).</p><form class="decide"><input type="hidden" name="p" value="recon"><label>Tanggal <input type="date" name="date" value="' . e($date) . '"></label><button>Tampilkan</button></form>';
    echo '<p class="verdict ' . ($diff ? 'bad' : 'ok') . '" data-diff="' . count($diff) . '">' . (count($rows) - count($diff)) . ' cocok, ' . count($diff) . ' selisih.</p>';
    if (!$rows) { echo '<p class="empty">Belum ada settlement antarbank pada tanggal ini.</p>'; return; }
    echo '<div class="scroll"><table><thead><tr><th>Transaksi</th><th>Ref switch</th><th class="num">Ledger</th><th class="num">Switch</th><th>Hasil</th></tr></thead><tbody>';
    foreach ($diff + $rows as $id => $r) {
        $why = !isset($r['ledger']) ? 'Uang sudah bergerak, belum dilunasi di ledger' : (!isset($r['switch']) ? 'Tidak ada di switch' : ($r['ledger'] !== $r['switch'] ? 'Nominal berbeda' : ''));
        echo '<tr><td><a href="?p=detail&amp;id=' . e(urlencode((string) $id)) . '">' . e($id) . '</a></td><td>' . e($r['ref'] ?? '-') . '</td><td class="num">' . (isset($r['ledger']) ? rp($r['ledger']) : '-') . '</td><td class="num">' . (isset($r['switch']) ? rp($r['switch']) : '-') . '</td><td><span class="pill s-' . ($why ? 'INVESTIGATION' : 'COMPLETED') . '">' . e($why ?: 'Cocok') . '</span></td></tr>';
    }
    echo '</tbody></table></div>';
}

ob_start();
$view = $page === 'detail' ? ['transfer.view', ['transfer.id' => mb_substr((string) ($_GET['id'] ?? ''), 0, 64)]] : ['backoffice.view', ['backoffice.page' => isset($menu[$page]) ? $page : 'approval']];
try {
    match ($page) {
        'investigation' => (function () { echo '<h1>Investigasi</h1><p class="muted">Transaksi yang statusnya di switch tetap tidak pasti setelah ditanyakan berulang kali.</p>'; table(transfers('INVESTIGATION'), 'Tidak ada transaksi yang perlu diselidiki.'); })(),
        'all' => (function () { echo '<h1>Semua transaksi</h1><p class="muted">100 transaksi terakhir.</p>'; table(transfers(''), 'Belum ada transaksi.'); })(),
        'detail' => detail((string) ($_GET['id'] ?? '')),
        'ledger' => ledger(),
        'recon' => recon(),
        default => (function () { echo '<h1>Persetujuan</h1><p class="muted">Nominal mulai Rp100 juta atau yang ditandai mesin fraud. Mulai Rp500 juta butuh dua petugas berbeda.</p>'; table(transfers('PENDING_APPROVAL'), 'Tidak ada transaksi yang menunggu persetujuan.'); })(),
    };
    audit($view[0], 'success', $view[1]);
} catch (DomainException $x) {
    audit($view[0], 'failure', $view[1] + ['event.reason' => $x->getMessage(), 'error.code' => $x->errorCode ?? '']);
    error_log('api: ' . $x->getMessage());
    $flash = $flash ?: ($x->getCode() === 404 ? 'Transaksi tidak ditemukan' : 'Layanan sedang terganggu, coba beberapa saat lagi');
}
$body = ob_get_clean();
?><!doctype html>
<html lang="id"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title><?= e($menu[$page] ?? 'Detail transaksi') ?> · Back office Arunika</title><link rel="stylesheet" href="/style.css"><link rel="icon" href="/favicon.svg"></head>
<body><header class="top"><a class="brand" href="/backoffice/">Arunika <span>Back office</span></a><nav><?php foreach ($menu as $k => $v) echo '<a href="?p=' . $k . '"' . ($k === $page ? ' aria-current="page"' : '') . '>' . e($v) . '</a>'; ?></nav>
<div class="who"><?= e($me['name']) ?> <button class="ghost" id="logout">Keluar</button></div></header>
<main class="office"><?php if ($flash) echo '<p class="notice bad" role="alert">' . e(ucfirst($flash)) . '</p>'; ?><?= $body ?></main>
<script type="module" src="/office.js"></script></body></html>
