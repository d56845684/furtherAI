#!/bin/sh
# Runs once on first `docker compose up` (docker-entrypoint-initdb.d).
# Applies migrations exactly like prod: 0001/0002 as superuser, the rest as migrator.
set -eu
PSQL="psql -v ON_ERROR_STOP=1 -U postgres -d postgres"

for db in litellm keycloak langfuse; do
  $PSQL -c "CREATE DATABASE $db"
done

$PSQL -f /migrations/0001_extensions_schemas.up.sql
$PSQL -f /migrations/0002_roles.up.sql
# local dev only: give login roles a password
for r in migrator authz_svc agent_gateway ingest_svc bff_svc auditor archiver; do
  $PSQL -c "DO \$\$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='$r') THEN EXECUTE format('ALTER ROLE %I PASSWORD %L', '$r', '${APP_DB_PASSWORD:-dev}'); END IF; END \$\$;"
done
for f in $(ls /migrations/*.up.sql | sort | tail -n +3); do
  echo "applying $f as migrator"
  { echo "SET ROLE migrator;"; cat "$f"; } | $PSQL
done
$PSQL -tAc "SELECT count(*) FROM audit.check_coverage()" | grep -qx 0 && echo "audit coverage OK"
