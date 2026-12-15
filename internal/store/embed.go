package store

import (
	"embed"
	"io/fs"
	"strconv"
	"strings"
)

// migrationsFS carries the versioned SQL migrations inside the binary, so the
// controller needs no migration files beside it at run time. Goose reads the
// embedded filesystem directly; there is no second copy of the SQL.
//
//go:embed migrations/*.sql
var migrationsFS embed.FS

// SupportedSchemaVersion reports the schema version this build speaks: the
// highest migration the binary carries.
//
// A restore uses it as the compatibility bound: a backup of an older schema
// is migrated forward on the next start, a backup of a newer schema is not
// readable by this build and is refused.
func SupportedSchemaVersion() (int64, error) {
	root, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return 0, err
	}
	entries, err := fs.ReadDir(root, ".")
	if err != nil {
		return 0, err
	}
	var highest int64
	for _, e := range entries {
		name := e.Name()
		prefix, _, ok := strings.Cut(name, "_")
		if !ok {
			continue
		}
		v, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			continue
		}
		if v > highest {
			highest = v
		}
	}
	if highest == 0 {
		return 0, nil
	}
	return highest, nil
}
