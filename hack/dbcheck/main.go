// Command dbcheck inspects a crush database's migration state: which goose
// versions are recorded, and whether the compaction columns and ledger table
// already exist. Used to diagnose migrations replayed after files were re-dated.
package main

import (
	"database/sql"
	"fmt"
	"os"
	"strings"

	_ "modernc.org/sqlite"
)

func main() {
	for _, path := range os.Args[1:] {
		fmt.Println("==", path)
		db, err := sql.Open("sqlite", path)
		if err != nil {
			fmt.Println("  open:", err)
			continue
		}
		list(db, "goose versions", "SELECT CAST(version_id AS TEXT) FROM goose_db_version WHERE version_id > 0 ORDER BY version_id")
		list(db, "tables", "SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")
		list(db, "sessions cols", "SELECT name FROM pragma_table_info('sessions') ORDER BY cid")
		list(db, "ledger ddl", "SELECT COALESCE(sql,'none') FROM sqlite_master WHERE name='compaction_ledger'")
		list(db, "goose table", "SELECT COALESCE(sql,'none') FROM sqlite_master WHERE name='goose_db_version'")
		list(db, "ledger idx", "SELECT COALESCE(sql,'none') FROM sqlite_master WHERE type='index' AND tbl_name='compaction_ledger'")

		var ledgerRows, cutSet sql.NullInt64
		_ = db.QueryRow(`SELECT COUNT(*) FROM compaction_ledger`).Scan(&ledgerRows)
		_ = db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE summary_cut_message_id IS NOT NULL`).Scan(&cutSet)
		fmt.Printf("  ledger rows: %v, sessions with summary_cut set: %v\n", ledgerRows.Int64, cutSet.Int64)

		rows, err := db.Query(`SELECT version_id FROM goose_db_version WHERE version_id > 0`)
		if err != nil {
			fmt.Println("  goose read:", err)
			_ = db.Close()
			continue
		}
		applied := map[int64]bool{}
		for rows.Next() {
			var v int64
			if err := rows.Scan(&v); err == nil {
				applied[v] = true
			}
		}
		_ = rows.Close()
		for _, v := range []int64{20261201000000, 20261201000001} {
			if !applied[v] {
				fmt.Printf("  PENDING %d\n", v)
			}
		}
		_ = db.Close()
	}
}

func list(db *sql.DB, label, query string) {
	rows, err := db.Query(query)
	if err != nil {
		fmt.Printf("  %s: err %v\n", label, err)
		return
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			fmt.Printf("  %s: scan err %v\n", label, err)
			return
		}
		out = append(out, s)
	}
	fmt.Printf("  %s: %s\n", label, strings.Join(out, ", "))
}
