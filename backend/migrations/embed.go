// Package migrations embeds the SQL files so the server binary can run them on startup.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
