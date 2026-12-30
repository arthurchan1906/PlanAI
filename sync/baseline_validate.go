package sync

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"

	pmdb "aipmc/db"
)

// baselineColumnDef is one canonical column definition for contract checks.
type baselineColumnDef struct {
	name    string
	typ     string
	notNull int
	pk      int
}

func (c baselineColumnDef) String() string {
	return fmt.Sprintf("%s:%s:nn=%d:pk=%d", c.name, strings.ToUpper(strings.TrimSpace(c.typ)), c.notNull, c.pk)
}

func tableColumnDefs(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, table string) ([]baselineColumnDef, error) {
	rows, err := q.Query("PRAGMA table_info(" + quoteIdent(table) + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []baselineColumnDef
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out = append(out, baselineColumnDef{name: name, typ: ctype, notNull: notnull, pk: pk})
	}
	return out, rows.Err()
}

func normalizeBaselineSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

type canonicalBaselineSchema struct {
	tables        map[string]string            // table name -> normalized CREATE SQL
	columns       map[string][]baselineColumnDef
	triggers      map[string]string            // trigger name -> normalized CREATE TRIGGER SQL
	triggerTable  map[string]string            // trigger name -> tbl_name
}

// loadCanonicalBaselineSchema builds the current canonical client schema in a
// throwaway in-memory database so a downloaded baseline can be compared to
// the exact schema this binary will run on.
func loadCanonicalBaselineSchema() (*canonicalBaselineSchema, error) {
	d, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer d.Close()
	// Keep the single in-memory connection for every query.
	d.SetMaxOpenConns(1)
	if err := pmdb.EnsureSchema(d); err != nil {
		return nil, fmt.Errorf("build canonical schema: %w", err)
	}
	cs := &canonicalBaselineSchema{
		tables:       map[string]string{},
		columns:      map[string][]baselineColumnDef{},
		triggers:     map[string]string{},
		triggerTable: map[string]string{},
	}
	rows, err := d.Query(`SELECT type, name, tbl_name, COALESCE(sql,'') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, err
	}
	type obj struct{ typ, name, tbl, sql string }
	var objs []obj
	for rows.Next() {
		var o obj
		if err := rows.Scan(&o.typ, &o.name, &o.tbl, &o.sql); err != nil {
			rows.Close()
			return nil, err
		}
		objs = append(objs, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, o := range objs {
		switch o.typ {
		case "table":
			cs.tables[o.name] = normalizeBaselineSQL(o.sql)
			cols, cerr := tableColumnDefs(d, o.name)
			if cerr != nil {
				return nil, cerr
			}
			cs.columns[o.name] = cols
		case "trigger":
			cs.triggers[o.name] = normalizeBaselineSQL(o.sql)
			cs.triggerTable[o.name] = o.tbl
		}
	}
	return cs, nil
}

// validateBaselineSchema checks a downloaded baseline before it is installed.
// It rejects executable/structural schema smuggling (views, unexpected
// triggers, virtual tables or unknown tables) and verifies registry table
// columns, shared row filters, and derived-column hygiene. Older M2 baselines
// (baseVersion < SchemaVersion) may carry an older subset of the schema (they
// are upgraded in place after install); unknown objects are still rejected
// and trigger/column definitions must match canonical for the current schema.
func validateBaselineSchema(d *sql.DB, baseVersion int) error {
	canon, err := loadCanonicalBaselineSchema()
	if err != nil {
		return err
	}
	rows, err := d.Query(`SELECT type, name, tbl_name, COALESCE(sql,'') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	if err != nil {
		return err
	}
	type obj struct{ typ, name, tbl, sql string }
	var objs []obj
	for rows.Next() {
		var o obj
		if err := rows.Scan(&o.typ, &o.name, &o.tbl, &o.sql); err != nil {
			rows.Close()
			return err
		}
		objs = append(objs, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	strict := baseVersion >= SchemaVersion
	presentTables := map[string]bool{}
	for _, o := range objs {
		switch o.typ {
		case "view":
			return fmt.Errorf("baseline contains unexpected view %q", o.name)
		case "trigger":
			wantSQL, ok := canon.triggers[o.name]
			if !ok {
				return fmt.Errorf("baseline contains unexpected trigger %q on %s", o.name, o.tbl)
			}
			if wantTbl := canon.triggerTable[o.name]; o.tbl != wantTbl {
				return fmt.Errorf("baseline trigger %s targets %s, want %s", o.name, o.tbl, wantTbl)
			}
			// Trigger SQL is always checked against the canonical definition: a
			// forged older user_version must not let an attacker keep a trigger
			// with a canonical name but arbitrary body (CREATE TRIGGER IF NOT
			// EXISTS during post-install upgrade would keep it).
			if normalizeBaselineSQL(o.sql) != wantSQL {
				return fmt.Errorf("baseline trigger %s definition does not match canonical schema", o.name)
			}
		case "table":
			if o.name == snapshotMetaTable {
				continue
			}
			canonSQL, ok := canon.tables[o.name]
			if !ok {
				return fmt.Errorf("baseline contains unexpected table %q", o.name)
			}
			presentTables[o.name] = true
			actualVirt := strings.HasPrefix(strings.ToUpper(strings.TrimSpace(o.sql)), "CREATE VIRTUAL TABLE")
			canonVirt := strings.HasPrefix(strings.ToUpper(strings.TrimSpace(canonSQL)), "CREATE VIRTUAL TABLE")
			if actualVirt != canonVirt {
				return fmt.Errorf("baseline table %q kind does not match canonical schema", o.name)
			}
			if actualVirt && normalizeBaselineSQL(o.sql) != canonSQL {
				return fmt.Errorf("baseline virtual table %q definition does not match canonical schema", o.name)
			}
			actualCols, cerr := tableColumnDefs(d, o.name)
			if cerr != nil {
				return fmt.Errorf("baseline table %s columns: %w", o.name, cerr)
			}
			canonCols := canon.columns[o.name]
			canonSet := make(map[string]baselineColumnDef, len(canonCols))
			for _, c := range canonCols {
				canonSet[c.name] = c
			}
			if strict {
				if len(actualCols) != len(canonCols) {
					return fmt.Errorf("baseline table %s has %d columns, want %d", o.name, len(actualCols), len(canonCols))
				}
				got := make([]string, len(actualCols))
				for i, c := range actualCols {
					got[i] = c.String()
				}
				want := make([]string, len(canonCols))
				for i, c := range canonCols {
					want[i] = c.String()
				}
				sort.Strings(got)
				sort.Strings(want)
				for i := range got {
					if got[i] != want[i] {
						return fmt.Errorf("baseline table %s column contract mismatch: got %s, want %s", o.name, got[i], want[i])
					}
				}
			} else {
				for _, c := range actualCols {
					cc, ok := canonSet[c.name]
					if !ok {
						return fmt.Errorf("baseline table %s has unexpected column %s", o.name, c.name)
					}
					if strings.ToUpper(strings.TrimSpace(c.typ)) != strings.ToUpper(strings.TrimSpace(cc.typ)) || c.pk != cc.pk {
						return fmt.Errorf("baseline table %s column %s definition does not match canonical schema", o.name, c.name)
					}
				}
			}
		}
	}
	// Device-local tables (business tables outside the shared registry plus
	// derived queues / sync-internal tables) must arrive empty in a shared
	// baseline; otherwise local data is silently shipped/installed.
	// Exception: the server's Bootstrap deliberately rebuilds
	// _aipmc_sync_revisions (one version-1 row per shared row) in the served
	// baseline, so that table is expected to be populated.
	for name := range snapshotEmptyTables {
		if name == "_aipmc_sync_revisions" {
			continue
		}
		if !presentTables[name] {
			continue
		}
		var n int
		if err := d.QueryRow("SELECT COUNT(*) FROM " + quoteIdent(name)).Scan(&n); err != nil {
			return fmt.Errorf("baseline local table %s probe: %w", name, err)
		}
		if n != 0 {
			return fmt.Errorf("baseline local table %s contains %d rows, must be empty", name, n)
		}
	}
	// The FTS index must be in its canonical empty state (no indexed content
	// from a local device in the shared baseline).
	if presentTables["fts5_index"] {
		if err := validateEmptyBaselineFTS(d); err != nil {
			return err
		}
	}
	// Shared row filters: rows excluded from sync must never ship in a baseline.
	for _, spec := range syncedTables {
		if spec.where == "" || !presentTables[spec.name] {
			continue
		}
		var bad int
		if err := d.QueryRow("SELECT COUNT(*) FROM " + quoteIdent(spec.name) + " WHERE NOT COALESCE((" + spec.where + "),0)").Scan(&bad); err != nil {
			return fmt.Errorf("baseline row filter %s: %w", spec.name, err)
		}
		if bad > 0 {
			return fmt.Errorf("baseline table %s contains %d rows outside the shared sync filter", spec.name, bad)
		}
	}
	// discussion_log.embedding_json is a local derived column and must be
	// empty in shared baselines (DATA-CLASSIFICATION.md).
	if presentTables["discussion_log"] {
		var hasCol int
		if err := d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('discussion_log') WHERE name='embedding_json'`).Scan(&hasCol); err != nil {
			return err
		}
		if hasCol > 0 {
			var bad int
			if err := d.QueryRow(`SELECT COUNT(*) FROM discussion_log WHERE embedding_json IS NOT NULL AND embedding_json <> ''`).Scan(&bad); err != nil {
				return fmt.Errorf("baseline discussion_log embedding_json: %w", err)
			}
			if bad > 0 {
				return fmt.Errorf("baseline discussion_log contains %d rows with derived embedding_json", bad)
			}
		}
	}
	return nil
}

// validateEmptyBaselineFTS checks the FTS5 virtual table and its shadow
// tables are in the canonical empty state produced by snapshot scrubbing.
func validateEmptyBaselineFTS(d *sql.DB) error {
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM fts5_index`).Scan(&n); err != nil {
		return fmt.Errorf("baseline fts5_index probe: %w", err)
	}
	if n != 0 {
		return fmt.Errorf("baseline fts5_index contains %d rows, must be empty", n)
	}
	for _, tc := range []struct {
		table string
		want  int
	}{
		{"fts5_index_config", 1},
		{"fts5_index_content", 0},
		{"fts5_index_data", 2},
		{"fts5_index_docsize", 0},
		{"fts5_index_idx", 0},
	} {
		var c int
		if err := d.QueryRow("SELECT COUNT(*) FROM " + quoteIdent(tc.table)).Scan(&c); err != nil {
			return fmt.Errorf("baseline %s probe: %w", tc.table, err)
		}
		if c != tc.want {
			return fmt.Errorf("baseline %s has %d rows, want canonical empty %d", tc.table, c, tc.want)
		}
	}
	return nil
}
