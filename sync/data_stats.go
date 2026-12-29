package sync

import (
	"database/sql"
	"sort"
	"strings"
	"time"
)

// TableStat is a structure/size-only summary of one table. No row content is
// read or emitted.
type TableStat struct {
	Table       string           `json:"table"`
	Rows        int64            `json:"rows"`
	Bytes       int64            `json:"bytes"`
	Columns     map[string]int64 `json:"columns,omitempty"`
	MaxRowBytes int64            `json:"max_row_bytes"`
	P95RowBytes int64            `json:"p95_row_bytes"`
	P99RowBytes int64            `json:"p99_row_bytes"`
	Last7d      int64            `json:"last_7d,omitempty"`
	Last30d     int64            `json:"last_30d,omitempty"`
}

// DiscussionSourceStat aggregates discussion_log by source and role (counts and
// total content bytes only).
type DiscussionSourceStat struct {
	Source string `json:"source"`
	Role   string `json:"role"`
	Rows   int64  `json:"rows"`
	Bytes  int64  `json:"bytes"`
}

// DataStatsReport is the JSON report printed by `aipmc sync stats`.
type DataStatsReport struct {
	GeneratedAt        string                 `json:"generated_at"`
	Tables             []TableStat            `json:"tables"`
	DiscussionBySource []DiscussionSourceStat `json:"discussion_by_source,omitempty"`
}

// DataStats computes table row counts, byte sizes (max / P95 / P99 row size)
// and recent-activity counts without reading row contents. Used to size the
// shared baseline / history backfill / large-record transport decisions.
func DataStats(db *sql.DB) (DataStatsReport, error) {
	rep := DataStatsReport{GeneratedAt: time.Now().UTC().Format(time.RFC3339)}
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return rep, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return rep, err
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return rep, err
	}
	rows.Close()

	cut7 := time.Now().UTC().AddDate(0, 0, -7).Format("2006-01-02")
	cut30 := time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02")
	for _, name := range names {
		// FTS shadow tables are internals of fts5_index; skip to avoid double
		// counting.
		if strings.HasPrefix(name, "fts5_index_") {
			continue
		}
		cols, cerr := tableColumnsOf(db, name)
		if cerr != nil {
			return rep, cerr
		}
		if len(cols) == 0 {
			continue
		}
		var parts []string
		for _, c := range cols {
			parts = append(parts, "COALESCE(LENGTH(CAST("+quoteIdent(c)+" AS BLOB)),0)")
		}
		q := "SELECT " + strings.Join(parts, ", ") + " FROM " + quoteIdent(name)
		lr, qerr := db.Query(q)
		if qerr != nil {
			return rep, qerr
		}
		var lens []int64
		var total int64
		colSums := make([]int64, len(cols))
		vals := make([]int64, len(cols))
		scanArgs := make([]any, len(cols))
		for i := range vals {
			scanArgs[i] = &vals[i]
		}
		for lr.Next() {
			if err := lr.Scan(scanArgs...); err != nil {
				lr.Close()
				return rep, err
			}
			var n int64
			for i, v := range vals {
				n += v
				colSums[i] += v
			}
			lens = append(lens, n)
			total += n
		}
		if err := lr.Err(); err != nil {
			lr.Close()
			return rep, err
		}
		lr.Close()
		st := TableStat{Table: name, Rows: int64(len(lens)), Bytes: total, Columns: map[string]int64{}}
		for i, c := range cols {
			if colSums[i] > 0 {
				st.Columns[c] = colSums[i]
			}
		}
		if len(lens) > 0 {
			sort.Slice(lens, func(i, j int) bool { return lens[i] < lens[j] })
			st.MaxRowBytes = lens[len(lens)-1]
			st.P95RowBytes = lens[percentileIndex(len(lens), 95)]
			st.P99RowBytes = lens[percentileIndex(len(lens), 99)]
		}
		hasCreated := false
		for _, c := range cols {
			if c == "created_at" {
				hasCreated = true
				break
			}
		}
		if hasCreated {
			if err := db.QueryRow("SELECT COUNT(*) FROM "+quoteIdent(name)+" WHERE created_at >= ?", cut7).Scan(&st.Last7d); err != nil {
				return rep, err
			}
			if err := db.QueryRow("SELECT COUNT(*) FROM "+quoteIdent(name)+" WHERE created_at >= ?", cut30).Scan(&st.Last30d); err != nil {
				return rep, err
			}
		}
		rep.Tables = append(rep.Tables, st)
	}

	if ok, _ := tableColumnsOf(db, "discussion_log"); len(ok) > 0 {
		dr, derr := db.Query(`SELECT source, role, COUNT(*), COALESCE(SUM(LENGTH(CAST(content AS BLOB))),0)
			FROM discussion_log GROUP BY source, role ORDER BY COUNT(*) DESC`)
		if derr != nil {
			return rep, derr
		}
		for dr.Next() {
			var d DiscussionSourceStat
			if err := dr.Scan(&d.Source, &d.Role, &d.Rows, &d.Bytes); err != nil {
				dr.Close()
				return rep, err
			}
			rep.DiscussionBySource = append(rep.DiscussionBySource, d)
		}
		if err := dr.Err(); err != nil {
			dr.Close()
			return rep, err
		}
		dr.Close()
	}
	return rep, nil
}

// percentileIndex returns the nearest-rank percentile index into a sorted
// slice of length n.
func percentileIndex(n, p int) int {
	if n <= 0 {
		return 0
	}
	idx := (p*n + 99) / 100
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return idx
}

func tableColumnsOf(db *sql.DB, table string) ([]string, error) {
	rows, err := db.Query("PRAGMA table_info(" + quoteIdent(table) + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}
