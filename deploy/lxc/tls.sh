#!/bin/sh
# 为 pve-ci server 生成自签证书（内网部署）。输出 /etc/pve-ci/server.{crt,key}。
# server 以 pve-ci 用户运行：root 执行时会自动把私钥属主交给 pve-ci（存在该用户时）。
set -eu
umask 077
CN=${1:-$(hostname -f 2>/dev/null || hostname)}
DAYS=${2:-825}
OUT=${3:-/etc/pve-ci}
mkdir -p "$OUT"
chmod 700 "$OUT"
if [ -f "$OUT/server.crt" ] || [ -f "$OUT/server.key" ]; then
  echo "tls: $OUT/server.crt or server.key already exists; move it away first" >&2
  exit 1
fi
openssl req -x509 -newkey rsa:3072 -nodes -sha256 -days "$DAYS" \
  -keyout "$OUT/server.key" -out "$OUT/server.crt" \
  -subj "/CN=$CN" \
  -addext "subjectAltName=DNS:$CN,IP:127.0.0.1" \
  -addext "keyUsage=critical,digitalSignature,keyEncipherment" \
  -addext "extendedKeyUsage=serverAuth"
chmod 600 "$OUT/server.key"
chmod 644 "$OUT/server.crt"
if [ "$(id -u)" -eq 0 ] && id pve-ci >/dev/null 2>&1; then
  chown pve-ci:pve-ci "$OUT/server.key" "$OUT/server.crt"
  # root 生成的 0700 目录如果留给 root，pve-ci 进程连证书文件都读不到（启动即失败）。
  if [ "$(stat -c %u "$OUT")" -eq 0 ]; then
    chown pve-ci:pve-ci "$OUT"
  fi
fi
echo "written $OUT/server.crt and $OUT/server.key (CN=$CN)"
