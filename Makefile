.PHONY: build test lint
build: ; go build ./...
test:  ; go test ./...
lint:  ; go vet ./... && govulncheck ./...

# integration tests against the compose stack (docker compose up -d postgres first)
test-integration:
	TEST_DATABASE_URL=postgres://authz_svc:$${APP_DB_PASSWORD:-dev}@localhost:55432/postgres \
	TEST_ADMIN_DATABASE_URL=postgres://postgres:$${POSTGRES_PASSWORD:-pg}@localhost:55432/postgres \
	TEST_GATEWAY_DATABASE_URL=postgres://agent_gateway:$${APP_DB_PASSWORD:-dev}@localhost:55432/postgres \
	TEST_BFF_DATABASE_URL=postgres://bff_svc:$${APP_DB_PASSWORD:-dev}@localhost:55432/postgres \
	TEST_AUDITOR_DATABASE_URL=postgres://auditor:$${APP_DB_PASSWORD:-dev}@localhost:55432/postgres \
	TEST_ARCHIVER_DATABASE_URL=postgres://archiver:$${APP_DB_PASSWORD:-dev}@localhost:55432/postgres \
	TEST_INGEST_DATABASE_URL=postgres://ingest_svc:$${APP_DB_PASSWORD:-dev}@localhost:55432/postgres \
	go test ./... -run Integration -count=1
