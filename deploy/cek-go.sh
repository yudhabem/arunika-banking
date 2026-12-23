#!/usr/bin/env bash
# Hanya membaca: apakah ketiga service Go hidup, dimasuki OneAgent, dan bebas error.
cd "$(dirname "$0")/.." || exit 1
for s in transfer account notification; do
  pid=$(docker inspect -f '{{.State.Pid}}' "arunika-$s-1")
  agent=$(grep -om1 'liboneagent[a-z]*\.so' "/proc/$pid/maps" || echo tidak)
  echo "$s: $(docker inspect -f '{{.State.Status}}, restart {{.RestartCount}}x' "arunika-$s-1"), OneAgent: $agent"
done
echo "Masalah di log Go sejak dipasang (kosong = tidak ada):"
docker compose logs --no-log-prefix transfer account notification | grep -E '"level":"(WARN|ERROR)"' | tail -5 | cut -c1-300
exit 0
