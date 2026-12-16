#!/bin/sh
# 为 pve-ci server 生成自签证书（内网部署）。输出 /etc/pve-ci/server.{crt,key}。
set -eu
umask 077
CN=${1:-$(hostname -f 2>/dev/null || hostname)}
DAYS=${2:-825}
OUT=${3:-/etc/pve-ci}
mkdir -p "$OUT"
chmod 700 "$OUT"
openssl req -x509 -newkey rsa:3072 -nodes -sha256 -days "$DAYS" \
  -keyout "$OUT/server.key" -out "$OUT/server.crt" \
  -subj "/CN=$CN" \
  -addext "subjectAltName=DNS:$CN,IP:127.0.0.1" \
  -addext "keyUsage=critical,digitalSignature,keyEncipherment" \
  -addext "extendedKeyUsage=serverAuth"
chmod 600 "$OUT/server.key"
chmod 644 "$OUT/server.crt"
echo "written $OUT/server.crt and $OUT/server.key (CN=$CN)"
