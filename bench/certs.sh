#!/usr/bin/env bash
# bench/certs.sh <outdir> <server-ip> -- throwaway mTLS certificates for a benchmark run.
set -euo pipefail
mkdir -p "$1"; cd "$1"
key() { openssl ecparam -name prime256v1 -genkey -noout -out "$1"; }
key ca-key.pem
openssl req -new -x509 -key ca-key.pem -days 7 -out ca.pem -subj "/CN=bench-ca"
for role in server client; do
    key "$role-key.pem"
    openssl req -new -key "$role-key.pem" -subj "/CN=$role" -out "$role.csr"
    printf 'subjectAltName=IP:%s\n' "$2" >"$role.ext"
    openssl x509 -req -in "$role.csr" -CA ca.pem -CAkey ca-key.pem -CAcreateserial \
        -days 7 -out "$role.pem" -extfile "$role.ext" 2>/dev/null
done
