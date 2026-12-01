// Package migrations embeds the SQL schema migrations and, separately, the
// demo data. Demo data is not a migration, so production never receives it.
package migrations

import "embed"

// FS holds the schema migrations (*.sql), applied in lexical order. Numbers
// are never reused: 002 was the demo seed, now demo/seed.sql.
//
//go:embed *.sql
var FS embed.FS

// DemoSeed inserts demo rows; every statement is idempotent.
//
//go:embed demo/seed.sql
var DemoSeed string
