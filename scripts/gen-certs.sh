#!/bin/sh
# Dev CA, one cert per service (CN = service name), a "client" cert for the
# host (curl / ingress stand-in) and the bff signing key — everything the
# mTLS override (compose.mtls.yaml) mounts. Output is gitignored.
# prod: cert-manager / SPIRE issue the service certs; the signing key comes
# from the secret store (BFF_SIGNING_KEY_PEM_FILE).
set -eu
out=${1:-deploy/certs}
mkdir -p "$out"; cd "$out"
[ -f ca.pem ] || openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -subj "/CN=agent-platform-dev-ca" \
  -keyout ca-key.pem -out ca.pem 2>/dev/null
for s in bff authz gateway ingest client; do
  [ -f "$s.pem" ] && continue
  openssl req -newkey rsa:2048 -nodes -subj "/CN=$s" -keyout "$s-key.pem" -out "$s.csr" 2>/dev/null
  printf 'subjectAltName=DNS:%s,DNS:localhost,IP:127.0.0.1\nextendedKeyUsage=serverAuth,clientAuth\n' "$s" > "$s.ext"
  openssl x509 -req -in "$s.csr" -CA ca.pem -CAkey ca-key.pem -CAcreateserial -days 825 -extfile "$s.ext" -out "$s.pem" 2>/dev/null
  rm -f "$s.csr" "$s.ext"
done
[ -f signing-key.pem ] || openssl genrsa -out signing-key.pem 2048 2>/dev/null
chmod 644 ./*-key.pem   # dev only: containers run as uid 65532 and read these as bind mounts
echo "certs in $out: $(ls | tr '\n' ' ')"
