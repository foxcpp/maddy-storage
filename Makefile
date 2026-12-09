GO := go
TMPDIR ?= /tmp
BINDIR := bin

.PHONY: imapctl
imapctl:
	@mkdir -p $(BINDIR)
	$(GO) build -o bin/imapctl ./cmd/imapctl

.PHONY: imapd
imapd:
	@mkdir -p $(BINDIR)
	$(GO) build -o bin/imapd ./cmd/imapd

.PHONY: generate-jetdb
generate-jetdb: generate-jetdb-sqlite generate-jetdb-postgres

.PHONE: generate-jetdb-sqlite
generate-jetdb-sqlite: imapctl
	@mkdir -p $(TMPDIR)/maddy-gen
	$(BINDIR)/imapctl --sqlite $(TMPDIR)/maddy-storage-jetdb-gen.db --blobfs $(TMPDIR)/maddy-gen db migrations-up
	$(GO) tool github.com/go-jet/jet/v2/cmd/jet -source=sqlite -dsn="$(TMPDIR)/maddy-storage-jetdb-gen.db" -path=internal/repository/sqlite/jetdb
	@rm $(TMPDIR)/maddy-storage-jetdb-gen.db

.PHONY: generate-jetdb-postgres
generate-jetdb-postgres: imapctl
	@docker rm -f jetdb-pg >/dev/null 2>&1 || true
	@docker run -d --rm --name jetdb-pg -e POSTGRES_PASSWORD=pw -e POSTGRES_DB=jetdb \
	  -p 55436:5432 postgres:16-alpine >/dev/null
	@for i in $$(seq 1 60); do PGPASSWORD=pw psql -h 127.0.0.1 -p 55436 -U postgres -d jetdb \
	  -c 'select 1' >/dev/null 2>&1 && break; sleep 0.5; done
	$(BINDIR)/imapctl \
	  --postgres "host=127.0.0.1 port=55436 user=postgres password=pw dbname=jetdb sslmode=disable" \
	  db migrations-up
	$(GO) tool github.com/go-jet/jet/v2/cmd/jet -source=postgres \
	  -dsn="host=127.0.0.1 port=55436 user=postgres password=pw dbname=jetdb sslmode=disable" \
	  -schema=public -skip-model \
	  -rel-table-path=table -path=$(TMPDIR)/maddy-jetdb-postgres
	@rm -rf internal/repository/postgres/jetdb
	@mkdir -p internal/repository/postgres/jetdb
	@cp -r $(TMPDIR)/maddy-jetdb-postgres/jetdb/public/table internal/repository/postgres/jetdb/
	@rm -rf $(TMPDIR)/maddy-jetdb-postgres
	docker rm -f jetdb-pg >/dev/null

.PHONY: unittest unittest-pg
unittest:
	@echo Running unit tests using default DB...
	$(GO) test -count=1 ./...
unittest-pg:
	@echo Rnning unit tests using PostgreSQL...
	TEST_DB=postgres $(GO) test -count=1 ./...

.PHONY: imaptest imaptest-pg
imaptest:
	@echo Running unit tests using default DB...
	$(GO) test -tags imaptest ./tests/imap2

imaptest-pg:
	@echo Running IMAP integrations tests using PostgreSQL....
	TEST_DB=postgres $(GO) test -tags imaptest -count=1 ./tests/imap2

test-compression:
	@echo Running IMAP integration tests with body compression enabled...
	$(GO) test -tags imaptest ./tests/imap2 -count=1 -test.compress=zstd

test-deduplication:
	@echo Running IMAP integration tests with attachment deduplication...
	$(GO) test -tags imaptest ./tests/imap2 -count=1 -test.deduplication

.PHONY: test-full
test-full: unittest imaptest unittest-pg imaptest-pg test-compression test-deduplication;

.PHONY: lint
lint:
	golangci-lint run ./...

