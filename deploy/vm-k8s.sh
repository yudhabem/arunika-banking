#!/usr/bin/env bash
# Memasang atau memperbarui Arunika di Kubernetes VM ini, memakai image yang sudah ada di Docker VM.
# Aman dijalankan berulang, dan tidak menyentuh versi Docker Compose. Pemakaian: bash deploy/vm-k8s.sh
set -euo pipefail
cd "$(dirname "$0")/.."
stop() { echo "BERHENTI: $1" >&2; exit 1; }
log=/var/log/arunika; o=deploy/kubernetes-vm; n="kubectl -n arunika"
images="arunika/postgres:17 jaegertracing/jaeger:2.23.0"
for s in gateway bff backoffice transfer account notification ledger fraud switch; do images="$images arunika/$s:2.0"; done

# ── Periksa semuanya sebelum mengubah apa pun ──
kubectl get nodes || stop "cluster tidak menjawab."
for i in $images; do docker image inspect "$i" >/dev/null 2>&1 || stop "image $i tidak ada di Docker VM ini."; done
kubectl get storageclass -o jsonpath='{.items[*].metadata.annotations.storageclass\.kubernetes\.io/is-default-class}' | grep -q true || stop "tidak ada StorageClass default, database tidak bisa menyimpan data."
used=$(kubectl get svc -A -o jsonpath='{range .items[*]}{.metadata.namespace} {.spec.ports[*].nodePort}{"\n"}{end}' | grep -v '^arunika ' | grep -wE '30090|30686' || true)
[ -z "$used" ] || stop "port 30090 atau 30686 sudah dipakai: $used"
if kubectl get ns arunika >/dev/null 2>&1; then
  [ -f $o/database.env ] || stop "namespace arunika sudah ada, tetapi bukan dibuat skrip ini."
  again=1
fi

if [ ! -f $o/database.env ]; then # hanya sekali: kata sandi database terkunci saat volume pertama dibuat
  umask 077
  web=$(sed -n 's/^DEMO_PASSWORD=//p' .env 2>/dev/null || true) # sama dengan versi Docker, supaya tidak perlu diingat dua kali
  printf 'JWT_SECRET=%s\nDEMO_PASSWORD=%s\n' "$(openssl rand -hex 32)" "${web:-$(openssl rand -hex 5)}" > $o/session.env
  printf 'PGDATABASE=bank\nPGUSER=bank\nPGPASSWORD=%s\n' "$(openssl rand -hex 16)" > $o/database.env
fi

echo "Memasukkan image dari Docker ke Kubernetes..."
docker save $images | ctr -n k8s.io images import --local --platform linux/amd64 - >/dev/null
have=$(ctr -n k8s.io images ls -q)
for i in $images; do grep -qx "docker.io/$i" <<<"$have" || stop "image $i gagal masuk ke Kubernetes."; done

install -d -o 1001 -m 755 $log # UID proses di dalam container
if command -v selinuxenabled >/dev/null && selinuxenabled; then chcon -R -t container_file_t -l s0 $log; fi # setara ":z" di Docker
# Setelah namespace dihapus, PV-nya masih terikat ke klaim lama. File log-nya tidak ikut terhapus.
[ "$(kubectl get pv arunika-logs --ignore-not-found -o jsonpath='{.status.phase}')" != Released ] || kubectl delete pv arunika-logs
start=$(date +%s)
kubectl apply -k $o
[ -z "${again:-}" ] || $n rollout restart deployment # tag image-nya sama, jadi pod harus diganti supaya memakai isi yang baru

echo "Menunggu semua pod siap..."
end=$((SECONDS + 240))
ok=1; for r in statefulset/postgres $($n get deployment -o name); do
  left=$((end - SECONDS)); $n rollout status "$r" --timeout="$((left > 5 ? left : 5))s" >/dev/null || ok=
done
$n get pods -o wide
if [ -n "$ok" ]; then
  pass=$(sed -n 's/^DEMO_PASSWORD=//p' $o/session.env)
  ip=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
  for _ in $(seq 15); do # login lalu baca saldo: melewati NGINX, Node.js, Go, Java, dan PostgreSQL
    cookie=$(curl -s -m 5 -D - -o /dev/null -H 'Content-Type: application/json' -d "{\"username\":\"budi\",\"password\":\"$pass\"}" "http://$ip:30090/api/login" | sed -n 's/^Set-Cookie: \(session=[^;]*\).*/\1/p' || true)
    if curl -sf -m 5 -H "Cookie: $cookie" "http://$ip:30090/api/accounts" | grep -q 1001000011; then
      for s in transfer account notification; do
        pid=$(pgrep -f "^/$s\$" | while read -r p; do if grep -q kubepods "/proc/$p/cgroup"; then echo "$p"; break; fi; done || true)
        echo "$s: OneAgent $(grep -om1 'liboneagentgo\.so' "/proc/${pid:-0}/maps" 2>/dev/null || echo 'belum masuk')"
      done
      ls -l $log/*.log || true
      for f in transaksi audit; do
        [ "$(stat -c %Y $log/$f.log 2>/dev/null || echo 0)" -ge "$start" ] || echo "PERHATIAN: $log/$f.log belum bertambah sejak pemasangan ini."
      done
      echo "Log transaksi: $log/transaksi.log, audit log: $log/audit.log (sama dengan versi Docker)."
      echo "ARUNIKA SIAP DI KUBERNETES: http://$ip:30090 (Jaeger: http://$ip:30686)"
      echo "Kata sandi web tersimpan di $(pwd)/$o/session.env (sama dengan versi Docker bila ada)."
      exit 0
    fi
    sleep 3
  done
fi
echo "GAGAL: belum siap. Kejadian dan log terakhir:" >&2
$n get events --sort-by=.lastTimestamp | tail -15
for d in $($n get pods --no-headers | awk '$2!="1/1"{print $1}'); do echo "== $d"; $n logs "$d" --tail 8 || true; done
exit 1
