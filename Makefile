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
generate-jetdb-postgres:
	@docker rm -f jetdb-pg >/dev/null 2>&1 || true
	@docker run -d --rm --name jetdb-pg -e POSTGRES_PASSWORD=pw -e POSTGRES_DB=jetdb \
	  -p 55436:5432 postgres:16-alpine >/dev/null
	@for i in $$(seq 1 60); do PGPASSWORD=pw psql -h 127.0.0.1 -p 55436 -U postgres -d jetdb \
	  -c 'select 1' >/dev/null 2>&1 && break; sleep 0.5; done
	# Apply only the Up half: the migration file contains a goose Down section that
	# would otherwise drop every table again, leaving jet nothing to introspect.
	@sed '/^-- +goose Down/,$$d' internal/repository/postgres/migrations/00001_init.sql \
	  > $(TMPDIR)/maddy-jetdb-pg.sql
	PGPASSWORD=pw psql -h 127.0.0.1 -p 55436 -U postgres -d jetdb -v ON_ERROR_STOP=1 \
	  -q -f $(TMPDIR)/maddy-jetdb-pg.sql
	@rm -f $(TMPDIR)/maddy-jetdb-pg.sql
	$(GO) tool github.com/go-jet/jet/v2/cmd/jet -source=postgres \
	  -dsn="host=127.0.0.1 port=55436 user=postgres password=pw dbname=jetdb sslmode=disable" \
	  -schema=public -skip-model \
	  -rel-table-path=table -path=$(TMPDIR)/maddy-jetdb-postgres
	@rm -rf internal/repository/postgres/jetdb
	@mkdir -p internal/repository/postgres/jetdb
	@cp -r $(TMPDIR)/maddy-jetdb-postgres/jetdb/public/table internal/repository/postgres/jetdb/
	@rm -rf $(TMPDIR)/maddy-jetdb-postgres
	docker rm -f jetdb-pg >/dev/null

.PHONY: unittest
unittest:
	$(GO) test ./...

.PHONY: imaptest
imaptest:
	$(GO) test -tags imaptest ./tests/imap2 

.PHONY: lint
lint:
	golangci-lint run ./...

