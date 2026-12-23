# Bank Arunika: demo core banking multi-bahasa

Bank fiktif dengan alur transfer seperti bank sungguhan: OTP, cek fraud, penahanan dana, persetujuan berjenjang,
pembukuan double-entry, kliring antarbank, jurnal balik, dan rekonsiliasi.

```
Browser ─► NGINX ─► Node.js (BFF, sesi) ─┬─► Go transfer ─┬─► Go account ──► Java (ledger double-entry)
             │                           │                ├─► Go notification
             │                           │                ├─► Python (fraud & AML)
             │                           │                └─► .NET (switch BI-FAST/SKN/RTGS)
             │                           ├─► Go account      (saldo, mutasi)
             │                           └─► Go notification (OTP, hasil transaksi)
             └─FastCGI─► PHP (back office) ─► Go transfer, Java, .NET
```

Semua service berbicara HTTP/JSON di port 8080 dan punya `/healthz`. PostgreSQL memakai skema terpisah per service.
Bila gagal, jawabannya selalu `{"error":{"code":"BIZ_...","message":"..."}}` dengan status HTTP yang sesuai.

| Service Go | Tugas | Alamat |
|---|---|---|
| [transfer](services/go/transfer) | Alur transaksi, OTP, persetujuan | `POST /transfers/inquiry`, `/transfers`, `/transfers/{id}/otp`, `/approval`, `/resolution`; `GET /transfers`, `/transfers/{id}` |
| [account](services/go/account) | Rekening, penahanan dana, jurnal | `GET /accounts`, `/accounts/{no}`, `/accounts/{no}/statement`; `POST /holds`, `/holds/{id}/release`, `/journals` |
| [notification](services/go/notification) | Pesan OTP dan hasil transaksi | `POST /notifications`; `GET /notifications` |

Yang sama di ketiganya (HTTP, kode error, telemetry) ada di [services/go/kit](services/go/kit).

## Jalankan dengan Docker

```powershell
docker compose up -d --build
```

Buka http://localhost:8080. Kata sandi semua pengguna: `demo123`.

| Pengguna | Peran |
|---|---|
| `budi`, `siti` | Nasabah |
| `dewi`, `rudi` | Petugas bank, masuk ke back office |

Pakai jendela privat untuk masuk sebagai petugas bersamaan dengan nasabah. Kode OTP muncul di "Ponsel simulasi".

Kembalikan ke data awal dengan `docker compose down -v`, lalu jalankan lagi. Untuk mengganti port, kata sandi, atau kunci,
buat file `.env` berisi `PORT`, `DB_PASSWORD`, `JWT_SECRET` (min. 32 karakter), `DEMO_PASSWORD`.

## Pasang di VM (Linux, tanpa internet)

Langkah 1 sama untuk Docker dan Kubernetes. Setelah itu pilih 2A atau 2B.

### 1. Kirim image dan file ke VM

Jalankan dari folder proyek di laptop, ganti `IP-VM`:

```powershell
docker compose build
docker tag postgres:17 arunika/postgres:17
docker save -o arunika-images.tar arunika/gateway:2.0 arunika/bff:2.0 arunika/backoffice:2.0 arunika/transfer:2.0 arunika/account:2.0 arunika/notification:2.0 arunika/ledger:2.0 arunika/fraud:2.0 arunika/switch:2.0 arunika/postgres:17 jaegertracing/jaeger:2.23.0
ssh root@IP-VM "mkdir -p arunika"
scp -r arunika-images.tar docker-compose.yml deploy root@IP-VM:arunika/
```

### 2A. Dengan Docker

Jalankan di VM. Web di port 8090, Jaeger di 16686, log mentah di `/var/log/arunika`:

```bash
bash arunika/deploy/vm.sh 8090 jaeger /var/log/arunika
```

[deploy/vm.sh](deploy/vm.sh) membuat kata sandi acak di `.env` pada pemasangan pertama, menyalakan aplikasi, dan memeriksanya.
Perintah yang sama dipakai untuk memperbarui; data dan kata sandi tetap. Hapus dengan `cd arunika && docker compose down` (data tetap ada; tambahkan `-v` untuk ikut menghapus data).

### 2B. Dengan Kubernetes

Untuk cluster satu node dengan containerd, tanpa registry dan tanpa load balancer. Docker di VM hanya dipakai untuk membaca paket image.
Jalankan di VM. Web di port 30090, Jaeger di 30686, log mentah di `/var/log/arunika` (folder yang sama dengan versi Docker,
jadi jalankan salah satu saja):

```bash
docker load -i arunika/arunika-images.tar
bash arunika/deploy/vm-k8s.sh
```

[deploy/vm-k8s.sh](deploy/vm-k8s.sh) memasukkan image ke cluster, membuat kata sandi acak di `deploy/kubernetes-vm/session.env`, lalu
meng-apply [deploy/kubernetes-vm](deploy/kubernetes-vm/kustomization.yaml). Perintah yang sama dipakai untuk memperbarui; data tetap.
Datanya terpisah dari versi Docker. Hapus dengan `kubectl delete ns arunika` (data ikut terhapus, file log tidak).

## Alur transaksi

```
PENDING_OTP → SCREENING → HOLDING → [PENDING_APPROVAL] → CAPTURING ─sesama Arunika─► COMPLETED
                                                             └► SUBMITTING ⇄ AWAITING_SETTLEMENT → SETTLING → COMPLETED
Dibatalkan sebelum dibukukan : RELEASING → REJECTED   (hold dilepas)
Ditolak bank tujuan          : REVERSING → REVERSED   (jurnal balik, biaya ikut kembali)
Status switch tidak pasti    : INVESTIGATION          (petugas memutuskan setelah rekonsiliasi)
```

Aturan yang dijaga:

- **Timeout bukan gagal.** Status ditanyakan dulu ke switch. Pesan hanya dikirim ulang jika switch memastikan belum pernah menerimanya.
- **Tidak ada debit ganda.** Setiap langkah idempoten, dari `Idempotency-Key` di browser sampai kunci unik jurnal.
- **Service boleh mati kapan saja.** State disimpan sebelum langkah berikutnya, dan orkestrator lain melanjutkan.
- **Mesin fraud mati tidak meloloskan transaksi.** Transaksinya dialihkan ke petugas.
- **Jurnal selalu seimbang,** dan database menolak saldo nasabah negatif.

| Aturan | Nilai |
|---|---|
| BI-FAST | maks. Rp250 juta, biaya Rp2.500 |
| SKN | maks. Rp1 miliar, biaya Rp2.900, batch tiap 20 detik |
| RTGS | di atas Rp100 juta, biaya Rp30.000 |
| Limit harian | Rp1 miliar per rekening |
| Persetujuan | 1 petugas mulai Rp100 juta, 2 petugas mulai Rp500 juta |

Hasil transfer antarbank ditentukan dua digit terakhir rekening tujuan (semuanya juga ada di tombol "Skenario siap pakai"):

| Akhiran | Yang terjadi |
|---|---|
| `00` | Rekening tidak ditemukan |
| `13` | Ditolak bank tujuan, dana dikembalikan |
| `66` / `67` | Kena / mirip daftar sanksi |
| `97` | Status tidak pernah jelas, masuk investigasi |
| `98` | Pesan hilang, dikirim ulang |
| `99` | Switch timeout, padahal uang sudah sampai |

## OpenTelemetry

Ketiga service Go mengirim trace lewat OTLP/HTTP sebagai `arunika-transfer`, `arunika-account`, dan `arunika-notification`.
Satu transaksi menjadi satu trace: span induk `Transfer <jalur>` mencakup waktu dari permintaan dibuat sampai final, dan di
bawahnya ada setiap langkah beserta panggilan antar-service. **Semua span di trace itu membawa atribut di bawah**, termasuk di
account dan notification: transfer meneruskannya lewat header `X-Arunika-Baggage`.

Binary Go di-link **dynamic** ke glibc (`CGO_ENABLED=1`, `-linkmode=external`) dan dijalankan di image distroless Debian,
karena OneAgent tidak mendukung image `scratch`. Build gagal sendiri bila binary-nya ternyata static.
Binary juga sengaja **tidak di-strip** (tanpa `-s -w`): saat di-strip, Dynatrace tidak menampilkan versi Go dan ikon service-nya bukan gopher.

| Isi | Atribut |
|---|---|
| Pengirim | `transfer.sender.name`, `.account`, `.bank`, `.username`, `.customer_id` |
| Penerima | `transfer.recipient.name`, `.account`, `.bank` |
| Jalur | `transfer.channel` (`ONUS`, `BIFAST`, `SKN`, `RTGS`) |
| Uang | `transfer.amount`, `.fee`, `.total`, `.currency` |
| Khusus account | `account.number`, `.name`, `.status`, `.balance`, `.available`, `hold.amount`, `journal.kind` |
| Khusus notification | `notification.id`, `.kind` (`OTP`, `STATUS`), `.channel`, `.customer_id` |
| Hasil | `transfer.id`, `.state`, `.reason`, `.note`, `.approvals_required`, `transfer.risk.score`, `.risk.reasons` |

Atribut `transfer.*` didefinisikan di satu tempat: [telemetry.go](services/go/transfer/telemetry.go). OTP tidak pernah dikirim.

Aktif hanya bila tujuan diisi di `.env`. Dengan Jaeger bawaan (trace di http://localhost:16686, hilang saat restart):

```
COMPOSE_PROFILES=tracing
OTEL_EXPORTER_OTLP_ENDPOINT=http://jaeger:4318
```

Dengan collector atau APM sendiri, isi alamat OTLP/HTTP-nya (biasanya port 4318) dan kosongkan `COMPOSE_PROFILES`. Token, bila perlu, lewat
`OTEL_EXPORTER_OTLP_HEADERS`. Di Kubernetes, isi `OTEL_EXPORTER_OTLP_ENDPOINT` di [deploy/base/kustomization.yaml](deploy/base/kustomization.yaml).

### Dynatrace

OneAgent di mesin host bisa membaca span OpenTelemetry di atas tanpa eksportir tambahan. Pengaturannya di Dynatrace, sekali saja:

1. **Settings > Collect and capture > General monitoring settings > OneAgent features**: nyalakan **OpenTelemetry (Go) [Opt-In]**.
2. Di bagian **Attribute capturing**, izinkan atribut `transfer.*`, `account.*`, `hold.*`, `journal.*`, `notification.*`, dan `error.*`
   (atau pilih *Allow all attributes*).
3. Mulai ulang ketiga service Go: `docker compose restart transfer account notification`.

Pustaka OpenTelemetry sengaja ditahan di versi **1.47**, versi tertinggi yang didukung OneAgent. Jangan naikkan sebelum OneAgent mendukungnya.

## Log transaksi dan Bindplane

Setiap perubahan status transaksi menghasilkan satu log dengan atribut yang sama seperti trace, ditambah
`transfer.previous_state`, `handled_by`, dan `trace_id` (untuk mencari trace-nya di Jaeger).

| Level | Kapan |
|---|---|
| INFO | Langkah berjalan normal |
| WARN | Gagal, ditolak, dikembalikan, dicoba ulang, atau permintaan/OTP tidak diterima |
| ERROR | Masuk investigasi, atau gangguan internal |

Setiap log WARN dan ERROR punya tiga atribut penyebab:

| Atribut | Isi |
|---|---|
| `error.type` | `BUSINESS`: aturan bisnis menolak, sistem normal. `TECHNICAL`: sistem bermasalah |
| `error.code` | Kode tetap, diawali `BIZ_` atau `TECH_`. Pakai ini untuk filter dan alarm |
| `error.message` | Penjelasan untuk dibaca manusia, bisa berubah |

Kode teknis berbentuk `TECH_<ACCOUNT, LEDGER, FRAUD, SWITCH, atau NOTIFICATION>_<TIMEOUT, UNAVAILABLE, atau ERROR>`, ditambah
`TECH_SWITCH_STATUS_UNKNOWN` dan `TECH_INTERNAL_ERROR`. Daftar kode bisnis: `grep -roh 'BIZ_[A-Z_]*' services | sort -u`.

Log selalu ada sebagai JSON di `docker compose logs transfer`. Bindplane bisa mengambilnya dengan salah satu cara:

**Lewat file mentah.** `deploy/vm.sh` (Docker) dan `deploy/vm-k8s.sh` (Kubernetes) sama-sama menulis satu baris JSON per log ke
`/var/log/arunika/transaksi.log` (dirotasi tiap 50 MB, paling banyak sekitar 550 MB). Di Bindplane:

1. Source **Filelog** dengan File Path `/var/log/arunika/transaksi.log`.
2. Processor **Parse JSON**: Source Field Type `Body`, Target Field Type `Attribute`, kedua kolom field dikosongkan.

**Lewat OTLP.** `bash deploy/vm.sh 8090 jaeger 5318` mengirim langsung ke source **OpenTelemetry (OTLP)**
(Logs, Listen Address `0.0.0.0`, HTTP Port `5318`, GRPC Port `0`); atributnya sudah terurai.

Lalu saring dengan processor **Filter by Condition**: Telemetry Type Logs, Action `include` (simpan yang cocok) atau `exclude` (buang yang cocok).

| Yang diloloskan (`include`) | Condition |
|---|---|
| Hanya RTGS | `attributes["transfer.channel"] == "RTGS"` |
| Mulai Rp100 juta | `attributes["transfer.amount"] != nil and attributes["transfer.amount"] >= 100000000` |
| Hasil akhir saja | `attributes["transfer.state"] == "COMPLETED" or attributes["transfer.state"] == "REVERSED" or attributes["transfer.state"] == "REJECTED" or attributes["transfer.state"] == "FAILED" or attributes["transfer.state"] == "EXPIRED"` |
| Error teknis saja | `attributes["error.type"] == "TECHNICAL"` |
| Error bisnis saja | `attributes["error.type"] == "BUSINESS"` |
| Satu rekening pengirim | `attributes["transfer.sender.account"] == "1001000011"` |
| Yang bermasalah | `severity_number >= SEVERITY_NUMBER_WARN` (OTLP), atau `attributes["level"] == "WARN" or attributes["level"] == "ERROR"` (file) |

Untuk menyimpan hasil saringan ke file di VM, pakai destination **File** (Logs): File Path `/var/log/arunika/transaksi.json`,
Create Directory aktif, Rotation Max File Size `50` dan Max Backups `10` (paling banyak sekitar 550 MB). Membacanya:

```bash
ssh root@IP-VM cat /var/log/arunika/transaksi.json | node deploy/baca-log.mjs
```

## Audit log untuk SIEM

Terpisah dari log transaksi: siapa, dari IP mana, melakukan apa, dan hasilnya. Satu baris JSON per kejadian di
`/var/log/arunika/audit.log` (VM, versi Docker maupun Kubernetes), dan selalu ada di stdout container `bff` dan `backoffice`.
Nama kolom mengikuti Elastic Common Schema. Kata sandi, OTP, dan cookie tidak pernah ditulis.

| `event.action` | Kejadian |
|---|---|
| `login`, `logout` | Gagal: `event.reason` = `wrong_password` atau `unknown_user` (nama yang diketik tidak dicatat) |
| `access.denied` | `no_session`, `invalid_signature` (cookie dipalsukan), `expired_session`, `wrong_role` |
| `transfer.inquiry`, `transfer.create`, `transfer.otp` | Aksi nasabah, dengan `error.code` bila gagal |
| `account.statement.view` | Mutasi rekening dibuka; rekening orang lain = `BIZ_ACCOUNT_NOT_OWNED` |
| `transfer.approve`, `.reject`, `.settle`, `.reverse` | Keputusan petugas |
| `transfer.view`, `backoffice.view` | Petugas membuka data; untuk nasabah hanya yang gagal |

Kolom tetap: `time`, `service.name`, `event.outcome` (`success`/`failure`), `user.name`, `user.role`, `source.ip`,
`http.request.method`, `url.path`, `user_agent.original`. Gabungkan dengan log transaksi lewat `transfer.id`.

- File dirotasi tiap 50 MB dan disimpan 10 buah. Penyimpanan jangka panjang dan perlindungan dari perubahan adalah tugas SIEM.
- Percobaan login di atas 20 kali per menit per IP ditolak NGINX (429) sebelum sampai ke audit log; lihat log container `gateway`.
- Di belakang load balancer atau Ingress, atur `real_ip` di NGINX supaya `source.ip` berisi IP asli, bukan IP load balancer.

Uji: `node tests/audit.mjs`.

## Kubernetes

Bangun image dengan `docker compose build`. Di Docker Desktop image langsung terbaca; untuk cluster lain, push ke registry
dan isi bagian `images:` di [deploy/kubernetes/kustomization.yaml](deploy/kubernetes/kustomization.yaml).

```powershell
kubectl apply -k deploy/kubernetes
```

Gateway memakai Service `LoadBalancer` di port 8080. Bila tidak tersedia, atau Compose masih memakai port itu:

```powershell
kubectl -n arunika port-forward svc/gateway 18080:8080
```

Hapus semuanya dengan `kubectl delete ns arunika`.

## OpenShift

Disiapkan untuk SCC `restricted-v2`: tanpa root, tanpa UID tetap, semua port di atas 1024. Langkah di bawah butuh route registry internal (`default-route`) yang sudah diaktifkan admin cluster.

```powershell
oc new-project arunika
```

```powershell
$reg = oc get route default-route -n openshift-image-registry -o jsonpath='{.spec.host}'
docker login -u (oc whoami) -p (oc whoami -t) $reg
foreach ($s in 'gateway','bff','backoffice','transfer','account','notification','ledger','fraud','switch') { docker tag "arunika/${s}:2.0" "$reg/arunika/${s}:2.0"; docker push "$reg/arunika/${s}:2.0" }
```

```powershell
oc apply -k deploy/openshift
```

Alamat HTTPS-nya: `oc get route arunika`.

## Uji

Butuh Node.js 20+ dan data awal (skenario Rp600 juta menghabiskan limit harian, jadi tidak bisa diulang tanpa reset).

```powershell
node tests/e2e.mjs
```

Uji alamat lain dengan `$env:BASE = 'http://localhost:18080'`.

## Sebelum dipakai di luar demo

- Kata sandi, `JWT_SECRET`, dan kata sandi database di repo ini adalah nilai demo yang bisa dibaca siapa saja. Ganti di `.env` dan di `secretGenerator` pada [deploy/base/kustomization.yaml](deploy/base/kustomization.yaml).
- Trace berisi nama dan nomor rekening utuh, dan Jaeger bawaan tidak punya login. Samarkan di `telemetry.go` sebelum memakai data nasabah asli.
- Pengguna tersimpan di memori BFF, OTP tampil di layar, dan HTTP antar-service belum memakai mTLS.
- PostgreSQL hanya satu pod, tanpa replika dan backup.
