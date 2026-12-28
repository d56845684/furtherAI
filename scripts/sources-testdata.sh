#!/bin/sh
# Throwaway databases for the connector contract test (internal/sources, TestIntegrationKinds):
# a MySQL and a ClickHouse container plus a scratch database in the local PostgreSQL, each with
# the same three rows. Prints the TEST_SRC_* variables to export. `down` removes them.
set -eu
NET=agent-platform_default
if [ "${1:-}" = down ]; then
  docker rm -f src-test-mysql src-test-clickhouse >/dev/null 2>&1 || true
  docker compose exec -T postgres psql -U postgres -qc "DROP DATABASE IF EXISTS src_test WITH (FORCE)" -c "DROP ROLE IF EXISTS src_reader"
  exit 0
fi
docker rm -f src-test-mysql src-test-clickhouse >/dev/null 2>&1 || true
docker run -d --name src-test-mysql --network $NET -p 23306:3306 -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=shop -e MYSQL_USER=reader -e MYSQL_PASSWORD=reader mysql:8.4 >/dev/null
docker run -d --name src-test-clickhouse --network $NET -p 28123:8123 -e CLICKHOUSE_USER=reader -e CLICKHOUSE_PASSWORD=reader -e CLICKHOUSE_DB=dw clickhouse/clickhouse-server:26.3 >/dev/null
docker compose exec -T postgres psql -U postgres -qc "DROP DATABASE IF EXISTS src_test WITH (FORCE)" -c "DROP ROLE IF EXISTS src_reader" -c "CREATE ROLE src_reader LOGIN PASSWORD 'reader'" -c "CREATE DATABASE src_test OWNER src_reader"
docker compose exec -T postgres psql -U postgres -d src_test -qc "CREATE TABLE conn_test (tenant text, amount int, loaded_at timestamptz DEFAULT now()); INSERT INTO conn_test (tenant, amount) VALUES ('t1',10),('t1',20),('t2',5); GRANT SELECT ON conn_test TO src_reader; ALTER TABLE conn_test OWNER TO postgres"
until docker exec src-test-mysql mysql -ureader -preader shop -e "SELECT 1" >/dev/null 2>&1; do sleep 2; done
docker exec src-test-mysql mysql -uroot -proot shop -e "CREATE TABLE conn_test (tenant varchar(64), amount int, loaded_at datetime DEFAULT (UTC_TIMESTAMP())); INSERT INTO conn_test (tenant, amount) VALUES ('t1',10),('t1',20),('t2',5);" 2>/dev/null
until docker exec src-test-clickhouse clickhouse-client -u reader --password reader -q "SELECT 1" >/dev/null 2>&1; do sleep 2; done
docker exec src-test-clickhouse clickhouse-client -u reader --password reader -d dw -q "CREATE TABLE conn_test (tenant String, amount Int32, loaded_at DateTime DEFAULT now()) ENGINE = MergeTree ORDER BY tenant" -q "INSERT INTO conn_test (tenant, amount) VALUES ('t1',10),('t1',20),('t2',5)"
cat <<VARS
export TEST_SRC_POSTGRES_URL=postgres://src_reader:reader@host.docker.internal:55432/src_test
export TEST_SRC_MYSQL_URL=mysql://reader:reader@host.docker.internal:23306/shop
export TEST_SRC_CLICKHOUSE_URL=http://reader:reader@host.docker.internal:28123/dw
VARS
