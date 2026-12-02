// Command dbfix repairs a crush database where the compaction migrations were
// re-dated after an earlier build had already applied them under different
// version numbers. goose replays those files and SQLite refuses the second
// ADD COLUMN, so startup dies with "duplicate column name".
//
// The fix is to finish the work the replay would have done, then record the
// two versions as applied so goose stops. It is idempotent and refuses to
// record a version whose objects are still missing, so a database that simply
// has not caught up is left for goose to handle normally.
//
// Usage:
//
//	go run ./hack/dbfix -apply <crush.db> ...
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"os"

	_ "modernc.org/sqlite"
)

const (
	summarizeColumns = 20261201000000
	ledgerVersion    = 20261201000001
	// mainHead is the newest migration on upstream/main. Recording a version
	// below an already-applied one would leave the database with gaps, which
	// goose rejects, so the repair only applies to databases that were fully
	// caught up before the compaction migrations were re-dated.
	mainHead = 20261130000000
)

func main() {
	apply := flag.Bool("apply", false, "write the repair instead of reporting it")
	drop := flag.Bool("drop-leftovers", false, "drop leftover compaction objects from an older build so goose can replay its own migrations")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: dbfix [-apply] <crush.db> ...")
		os.Exit(2)
	}
	for _, path := range flag.Args() {
		if *drop {
			if err := dropLeftovers(path, *apply); err != nil {
				fmt.Printf("%s: %v\n", path, err)
			}
			continue
		}
		if err := repair(path, *apply); err != nil {
			fmt.Printf("%s: %v\n", path, err)
			continue
		}
		fmt.Printf("%s: ok\n", path)
	}
}

func repair(path string, apply bool) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()

	columns, err := sessionColumns(db)
	if err != nil {
		return err
	}
	applied, err := gooseVersions(db)
	if err != nil {
		return err
	}

	// The columns migration is the one that cannot replay: SQLite has no
	// "ADD COLUMN IF NOT EXISTS", so the missing pair is added by hand and
	// the version is then recorded.
	var add []string
	for _, column := range []string{"summary_cut_message_id", "prev_summary_message_id", "prev_summary_cut_message_id"} {
		if !columns[column] {
			add = append(add, column)
		}
	}
	ledgerReady, err := ledgerComplete(db)
	if err != nil {
		return err
	}

	appliedMax, err := maxGooseVersion(db)
	if err != nil {
		return err
	}
	if appliedMax < mainHead {
		return fmt.Errorf("only caught up to %d; goose can run these migrations normally, leaving it alone", appliedMax)
	}

	fmt.Printf("%s:\n", path)
	fmt.Printf("  add columns: %v\n", add)
	fmt.Printf("  record %d: %v\n", summarizeColumns, applied[summarizeColumns])
	fmt.Printf("  record %d: %v (ledger table and index present: %v)\n", ledgerVersion, applied[ledgerVersion], ledgerReady)
	if !apply {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, column := range add {
		if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN " + column + " TEXT"); err != nil {
			return fmt.Errorf("add %s: %w", column, err)
		}
	}
	if !applied[summarizeColumns] {
		if err := record(tx, summarizeColumns); err != nil {
			return err
		}
	}
	if !applied[ledgerVersion] {
		if !ledgerReady {
			return fmt.Errorf("%d not applied and ledger objects missing; leaving goose to run it", ledgerVersion)
		}
		if err := record(tx, ledgerVersion); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// dropLeftovers handles databases where an older build created the compaction
// objects without goose ever recording the current migration files. Their
// replay would die on "duplicate column name", so the leftovers are removed
// and goose recreates them in order. It refuses to run when the ledger holds
// rows, because those would be lost rather than rebuilt.
func dropLeftovers(path string, apply bool) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()

	var ledgerRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM compaction_ledger`).Scan(&ledgerRows); err == nil && ledgerRows > 0 {
		return fmt.Errorf("%d ledger rows would be lost; repair by hand instead", ledgerRows)
	}
	columns, err := sessionColumns(db)
	if err != nil {
		return err
	}
	var drop []string
	for _, column := range []string{"summary_cut_message_id", "prev_summary_message_id", "prev_summary_cut_message_id"} {
		if columns[column] {
			drop = append(drop, column)
		}
	}
	fmt.Printf("%s:\n  drop columns: %v\n  drop table: compaction_ledger\n", path, drop)
	if !apply {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_compaction_ledger_session_seq`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE IF EXISTS compaction_ledger`); err != nil {
		return err
	}
	for _, column := range drop {
		if _, err := tx.Exec("ALTER TABLE sessions DROP COLUMN " + column); err != nil {
			return fmt.Errorf("drop %s: %w", column, err)
		}
	}
	return tx.Commit()
}

func sessionColumns(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('sessions')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns[name] = true
	}
	return columns, rows.Err()
}

func maxGooseVersion(db *sql.DB) (int64, error) {
	var max int64
	err := db.QueryRow(`SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version`).Scan(&max)
	return max, err
}

func gooseVersions(db *sql.DB) (map[int64]bool, error) {
	rows, err := db.Query(`SELECT version_id FROM goose_db_version WHERE version_id > 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := map[int64]bool{}
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		versions[v] = true
	}
	return versions, rows.Err()
}

// ledgerComplete reports whether the ledger migration's objects exist, which
// is what makes recording its version honest.
func ledgerComplete(db *sql.DB) (bool, error) {
	var tables, indexes int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='compaction_ledger'`).Scan(&tables); err != nil {
		return false, err
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_compaction_ledger_session_seq'`).Scan(&indexes); err != nil {
		return false, err
	}
	return tables == 1 && indexes == 1, nil
}

func record(tx *sql.Tx, version int64) error {
	_, err := tx.Exec(
		`INSERT INTO goose_db_version (version_id, is_applied) SELECT ?, 0 WHERE NOT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = ?)`,
		version, version,
	)
	if err != nil {
		return fmt.Errorf("record %d: %w", version, err)
	}
	return nil
}
