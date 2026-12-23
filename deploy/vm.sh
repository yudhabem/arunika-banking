#!/usr/bin/env bash
# Memasang atau memperbarui Arunika di VM dari arunika-images.tar. Aman dijalankan berulang.
# Pemakaian: bash deploy/vm.sh [port] [jaeger] [log]
#   jaeger   : menyalakan tracing beserta tampilannya
#   log      : folder di VM ini tempat log mentah ditulis (bawaan: /var/log/arunika, sama dengan versi Kubernetes),
#              atau port HTTP collector OTLP di VM ini (mis. 5318). Hanya salah satu yang aktif.
set -euo pipefail
cd "$(dirname "$0")/.."

free() { # berhenti sebelum mengubah apa pun bila port milik aplikasi lain
  if (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; then echo "BERHENTI: port $1 sudah dipakai aplikasi lain." >&2; exit 1; fi
}
if [ ! -f .env ]; then # hanya sekali: kata sandi database terkunci saat volume pertama dibuat
  port=${1:-8090}
  free "$port"
  umask 077
  cat > .env <<ENV
PORT=$port
POSTGRES_IMAGE=arunika/postgres:17
DB_PASSWORD=$(openssl rand -hex 16)
JWT_SECRET=$(openssl rand -hex 32)
DEMO_PASSWORD=$(openssl rand -hex 5)
ENV
fi
if [ "${2:-}" = jaeger ] && ! grep -q '^OTEL_EXPORTER_OTLP_ENDPOINT=' .env; then
  ui=${JAEGER_PORT:-16686}
  free "$ui"
  printf 'COMPOSE_PROFILES=tracing\nOTEL_EXPORTER_OTLP_ENDPOINT=http://jaeger:4318\nJAEGER_PORT=%s\n' "$ui" >> .env
fi
sed -i 's#^\(OTEL_EXPORTER_OTLP_ENDPOINT=http://jaeger:\)4317$#\14318#' .env # versi lama mengirim lewat gRPC
log=${3:-}
grep -qE '^(LOG_DIR|OTEL_EXPORTER_OTLP_LOGS_ENDPOINT)=' .env || log=${log:-/var/log/arunika}
if [ -n "$log" ]; then
  sed -i '/^OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=/d; /^LOG_DIR=/d' .env
  case $log in
    /*) install -d -o 1001 -m 755 "$log" # UID proses di dalam container
        echo "LOG_DIR=$log" >> .env ;;
    *)  echo "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://host.docker.internal:$log" >> .env ;;
  esac
fi
port=$(sed -n 's/^PORT=//p' .env)
chmod 644 deploy/base/init.sql # dibaca oleh user postgres di dalam container

docker load -q -i arunika-images.tar
docker compose up -d --no-build --remove-orphans # container versi lama (orchestrator) ikut dibersihkan

echo "Menunggu semua service siap..."
pass=$(sed -n 's/^DEMO_PASSWORD=//p' .env)
for _ in $(seq 40); do # login lalu baca saldo: melewati NGINX, Node.js, Go, Java, dan PostgreSQL
  cookie=$(curl -s -m 5 -D - -o /dev/null -H 'Content-Type: application/json' -d "{\"username\":\"budi\",\"password\":\"$pass\"}" "http://127.0.0.1:$port/api/login" | sed -n 's/^Set-Cookie: \(session=[^;]*\).*/\1/p' || true)
  if curl -sf -m 5 -H "Cookie: $cookie" "http://127.0.0.1:$port/api/accounts" | grep -q 1001000011; then
    docker compose ps --format 'table {{.Service}}\t{{.Status}}'
    echo "ARUNIKA SIAP di port $port. Kata sandi web: $pass (tersimpan di $(pwd)/.env)"
    ui=$(sed -n 's/^JAEGER_PORT=//p' .env)
    [ -z "$ui" ] || echo "Jaeger (trace) di port $ui."
    logs=$(sed -n 's/^OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=//p' .env)
    [ -z "$logs" ] || echo "Log transaksi dikirim ke $logs."
    dir=$(sed -n 's/^LOG_DIR=//p' .env)
    [ -z "$dir" ] || { ls -l "$dir"/*.log; echo "Log transaksi mentah ditulis ke $dir/transaksi.log."; echo "Audit log untuk SIEM ditulis ke $dir/audit.log."; }
    exit 0
  fi
  sleep 4
done
echo "GAGAL: belum siap. Log terakhir:" >&2
docker compose ps -a; docker compose logs --tail 15
exit 1
