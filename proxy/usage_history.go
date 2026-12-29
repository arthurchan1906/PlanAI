package proxy

import (
	"context"
	"database/sql"
	_ "embed"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed usage.html
var usageHTML []byte

func usagePage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	w.Write(usageHTML)
}

var usageHome = os.UserHomeDir

// One database per OS user: the standalone proxy and the web server are
// separate processes. Never persist request bodies, credentials or session IDs.
func openUsageDB(ctx context.Context) (*sql.DB, error) {
	home, err := usageHome()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, ".aipmc")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "proxy-usage.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	d, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(1500)")
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	_, err = d.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS hourly (
 bucket TEXT NOT NULL,agent TEXT NOT NULL,model TEXT NOT NULL,
 calls INTEGER NOT NULL, measured INTEGER NOT NULL,
 input INTEGER NOT NULL, output INTEGER NOT NULL, hit INTEGER NOT NULL,
 created INTEGER NOT NULL, reported_input INTEGER NOT NULL, reported_calls INTEGER NOT NULL,
 PRIMARY KEY(bucket,agent,model)) WITHOUT ROWID`)
	if err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

type usageBucket struct {
	Bucket        string `json:"bucket"`
	Agent         string `json:"agent"`
	Model         string `json:"model"`
	Calls         int64  `json:"calls"`
	Measured      int64  `json:"measured"`
	Input         int64  `json:"input"`
	Output        int64  `json:"output"`
	Hit           int64  `json:"hit"`
	Created       int64  `json:"created"`
	ReportedInput int64  `json:"reported_input"`
	ReportedCalls int64  `json:"reported_calls"`
}

func saveUsage(now time.Time, rec TokenUsageRecord) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	d, err := openUsageDB(ctx)
	if err != nil {
		return err
	}
	defer d.Close()
	in, out := max(0, rec.PromptTokens), max(0, rec.CompletionTokens)
	hit, reported := 0, 0
	if rec.CacheReported && in > 0 && rec.CacheHitTokens >= 0 && rec.CacheHitTokens <= in {
		hit = rec.CacheHitTokens
		reported = in
	}
	_, err = d.ExecContext(ctx, `INSERT INTO hourly VALUES(?,?,?,1,?,?,?,?,?,?,?)
 ON CONFLICT(bucket,agent,model) DO UPDATE SET calls=calls+1, measured=measured+excluded.measured,
 input=input+excluded.input, output=output+excluded.output,hit=hit+excluded.hit,created=created+excluded.created,
 reported_input=reported_input+excluded.reported_input,reported_calls=reported_calls+excluded.reported_calls`,
		now.Format("2006-01-02T15"), rec.Agent, rec.Model, in > 0 || out > 0, in, out, hit, max(0, rec.CacheCreationTokens), reported, reported > 0)
	return err
}

func recordHourly(rec TokenUsageRecord) {
	if err := saveUsage(time.Now(), rec); err != nil {
		log.Printf("[PROXY] token statistics unavailable: %v", err)
	}
}

func usageHistory(ctx context.Context, now time.Time, days int) ([]usageBucket, error) {
	d, err := openUsageDB(ctx)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	start := now.AddDate(0, 0, 1-days).Format("2006-01-02")
	rows, err := d.QueryContext(ctx, `SELECT bucket,agent,model,calls,measured,input,output,hit,created,reported_input,reported_calls
 FROM hourly WHERE bucket>=? AND bucket<=? ORDER BY bucket,agent,model`, start, now.Format("2006-01-02T15"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	data := []usageBucket{}
	for rows.Next() {
		var b usageBucket
		if err := rows.Scan(&b.Bucket, &b.Agent, &b.Model, &b.Calls, &b.Measured, &b.Input, &b.Output, &b.Hit, &b.Created, &b.ReportedInput, &b.ReportedCalls); err != nil {
			return nil, err
		}
		data = append(data, b)
	}
	return data, rows.Err()
}

func handleUsageHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	days := 7
	if v := r.URL.Query().Get("days"); v != "" {
		days, _ = strconv.Atoi(v)
		if days != 1 && days != 7 && days != 30 {
			http.Error(w, "days must be 1, 7 or 30", 400)
			return
		}
	}
	now := time.Now()
	rows, err := usageHistory(r.Context(), now, days)
	if err != nil {
		log.Printf("[PROXY] usage history: %v", err)
		http.Error(w, "usage history unavailable", 503)
		return
	}
	writeJSON(w, 200, map[string]any{"rows": rows, "days": days, "as_of": now.Format(time.RFC3339)})
}
