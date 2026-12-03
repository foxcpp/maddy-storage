//go:build postgres

// Package postgres provides the PostgreSQL storage backend.
package postgres

// The dependencies below are declared here because the backend and its test
// fixtures are built only under the "postgres" build tag: without a real
// import somewhere in the tree, `go mod tidy` drops them from go.mod again.
//
// The stdlib import is not just bookkeeping -- it registers the "pgx"
// database/sql driver name that the fixtures and the driver plugin open DSNs
// with. The testcontainers imports are blank because each fixture package
// imports the symbols it actually uses; they are listed here so the module
// graph keeps them.
import (
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/testcontainers/testcontainers-go"
	_ "github.com/testcontainers/testcontainers-go/modules/postgres"
)
