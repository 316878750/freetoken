// Package migrations embeds the SQL migration files so the binary can migrate
// itself without shipping loose files.
package migrations

import "embed"

// FS contains all *.sql migration files at the repository root's migrations/.
//
//go:embed *.sql
var FS embed.FS
