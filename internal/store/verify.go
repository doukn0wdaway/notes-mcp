package store

import (
	"database/sql"
	"fmt"
)

// VerifyReport is what a backup check found.
type VerifyReport struct {
	Path      string
	Version   int
	Records   int
	Blocks    int
	Integrity string
}

// Verify opens path read-only and checks that it is a usable database:
// integrity passes, the schema version is known, and record/block are readable.
// It never writes, so it is safe against a live backup directory and against
// files owned by another uid. A backup that fails here must not be trusted.
func Verify(path string) (VerifyReport, error) {
	r := VerifyReport{Path: path}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=query_only(1)")
	if err != nil {
		return r, err
	}
	defer db.Close()

	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&r.Integrity); err != nil {
		return r, err
	}
	if r.Integrity != "ok" {
		return r, fmt.Errorf("integrity: %s", r.Integrity)
	}
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&r.Version); err != nil {
		return r, err
	}
	if r.Version == 0 || r.Version > SchemaVersion {
		return r, fmt.Errorf("schema version %d, this build knows 1..%d", r.Version, SchemaVersion)
	}
	if err := db.QueryRow(`SELECT count(*) FROM record`).Scan(&r.Records); err != nil {
		return r, err
	}
	if err := db.QueryRow(`SELECT count(*) FROM block`).Scan(&r.Blocks); err != nil {
		return r, err
	}
	return r, nil
}
