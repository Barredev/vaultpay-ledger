package migrations

import "embed"

// FS embeds all SQL migration files directly into the Go binary so deployments
// and tests never depend on external file paths or CLI tools.
//
//go:embed *.sql
var FS embed.FS
