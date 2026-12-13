// Package sqlite copies the data of a SQLite database at the final SQLite
// schema version (migrations in this directory) into an empty Postgres
// database migrated with internal/database/migrations.
package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/mattn/go-sqlite3"
)

// FinalVersion is the last SQLite migration. Import refuses other versions.
const FinalVersion = "20261022183000"

// Tables in an order that satisfies every foreign key.
var Tables = []string{
	"users", "sessions", "settings", "passkeys", "channels", "subscriptions", "videos", "views",
	"app_configuration", "playlists", "playlist_items", "youtube_sync_accounts", "youtube_sync_targets",
	"youtube_tv_sync_accounts", "podcast_shows", "podcast_feed_aliases", "podcast_episode_transcripts",
	"podcast_segment_analyses", "podcast_episode_segments", "podcast_transcript_contents",
	"podcast_processing_jobs", "podcast_transcription_slots", "podcast_source_validations",
}

type TableReport struct {
	Table    string
	Rows     int
	Checksum string
}

type column struct {
	name, pgType string
}

// Import copies every table in one Postgres transaction and verifies row
// counts and content checksums before committing. The SQLite file is opened
// read-only; stop the application that writes it first.
func Import(ctx context.Context, sqlitePath, postgresURL string) ([]TableReport, error) {
	src, err := sql.Open("sqlite3", "file:"+sqlitePath+"?mode=ro&_fk=1")
	if err != nil {
		return nil, err
	}
	defer src.Close()
	src.SetMaxOpenConns(1)
	if err := checkSourceVersion(ctx, src); err != nil {
		return nil, err
	}

	dst, err := pgx.Connect(ctx, postgresURL)
	if err != nil {
		return nil, err
	}
	defer dst.Close(context.Background())
	tx, err := dst.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background())

	var reports []TableReport
	for _, table := range Tables {
		report, err := copyTable(ctx, src, tx, table)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", table, err)
		}
		reports = append(reports, report)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	_, _ = dst.Exec(ctx, "ANALYZE")
	return reports, nil
}

func checkSourceVersion(ctx context.Context, src *sql.DB) error {
	var version sql.NullString
	var failed int
	err := src.QueryRowContext(ctx, `SELECT MAX(version), SUM(CASE WHEN error IS NOT NULL AND error != '' THEN 1 ELSE 0 END) FROM atlas_schema_revisions`).Scan(&version, &failed)
	if err != nil {
		return fmt.Errorf("read SQLite schema version: %w", err)
	}
	if version.String != FinalVersion || failed > 0 {
		return fmt.Errorf("SQLite schema is at %q with %d failed migrations; apply SQLite migrations through %s first", version.String, failed, FinalVersion)
	}
	return nil
}

func copyTable(ctx context.Context, src *sql.DB, tx pgx.Tx, table string) (TableReport, error) {
	columns, primaryKey, err := targetColumns(ctx, tx, table)
	if err != nil {
		return TableReport{}, err
	}
	sourceColumns, err := sqliteColumns(ctx, src, table)
	if err != nil {
		return TableReport{}, err
	}
	// Every source column must have a destination. Destination-only columns
	// were added after SQLite and take their defaults.
	var copied []column
	for _, name := range sourceColumns {
		c, ok := columns[name]
		if !ok {
			return TableReport{}, fmt.Errorf("column %s has no Postgres equivalent", name)
		}
		copied = append(copied, c)
	}
	var existing int
	if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %q`, table)).Scan(&existing); err != nil {
		return TableReport{}, err
	}
	if existing != 0 {
		return TableReport{}, fmt.Errorf("destination already has %d rows; import requires an empty database", existing)
	}

	// Timestamps are read as text and parsed here, so an unparseable value
	// fails the import instead of becoming a zero time.
	var selects, names []string
	for _, c := range copied {
		names = append(names, c.name)
		if c.pgType == "timestamp with time zone" {
			selects = append(selects, fmt.Sprintf("CAST(%q AS TEXT)", c.name))
		} else {
			selects = append(selects, fmt.Sprintf("%q", c.name))
		}
	}
	var order []string
	for _, k := range primaryKey {
		order = append(order, fmt.Sprintf("%q", k))
	}
	rows, err := src.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %q ORDER BY %s", strings.Join(selects, ", "), table, strings.Join(order, ", ")))
	if err != nil {
		return TableReport{}, err
	}
	var values [][]any
	sourceHash := sha256.New()
	for rows.Next() {
		raw := make([]any, len(copied))
		ptrs := make([]any, len(copied))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			rows.Close()
			return TableReport{}, err
		}
		row := make([]any, len(copied))
		for i, c := range copied {
			if row[i], err = convert(raw[i], c.pgType); err != nil {
				rows.Close()
				return TableReport{}, fmt.Errorf("row %d column %s: %w", len(values)+1, c.name, err)
			}
		}
		hashRow(sourceHash, row)
		values = append(values, row)
	}
	if err := rows.Err(); err != nil {
		return TableReport{}, err
	}
	rows.Close()

	if _, err := tx.CopyFrom(ctx, pgx.Identifier{table}, names, pgx.CopyFromRows(values)); err != nil {
		return TableReport{}, err
	}

	// Read the copy back in the same order; text keys sort bytewise like SQLite.
	var collated []string
	for _, k := range primaryKey {
		if columns[k].pgType == "text" {
			collated = append(collated, fmt.Sprintf(`%q COLLATE "C"`, k))
		} else {
			collated = append(collated, fmt.Sprintf("%q", k))
		}
	}
	var quoted []string
	for _, n := range names {
		quoted = append(quoted, fmt.Sprintf("%q", n))
	}
	back, err := tx.Query(ctx, fmt.Sprintf("SELECT %s FROM %q ORDER BY %s", strings.Join(quoted, ", "), table, strings.Join(collated, ", ")))
	if err != nil {
		return TableReport{}, err
	}
	targetHash := sha256.New()
	count := 0
	for back.Next() {
		row, err := back.Values()
		if err != nil {
			back.Close()
			return TableReport{}, err
		}
		hashRow(targetHash, row)
		count++
	}
	back.Close()
	if err := back.Err(); err != nil {
		return TableReport{}, err
	}
	if count != len(values) {
		return TableReport{}, fmt.Errorf("copied %d rows but read back %d", len(values), count)
	}
	sourceSum, targetSum := hex.EncodeToString(sourceHash.Sum(nil)), hex.EncodeToString(targetHash.Sum(nil))
	if sourceSum != targetSum {
		return TableReport{}, fmt.Errorf("content checksum mismatch: source %s, copy %s", sourceSum, targetSum)
	}
	return TableReport{Table: table, Rows: count, Checksum: sourceSum[:16]}, nil
}

func targetColumns(ctx context.Context, tx pgx.Tx, table string) (map[string]column, []string, error) {
	rows, err := tx.Query(ctx, `SELECT column_name, data_type FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1`, table)
	if err != nil {
		return nil, nil, err
	}
	columns := map[string]column{}
	for rows.Next() {
		var c column
		if err := rows.Scan(&c.name, &c.pgType); err != nil {
			rows.Close()
			return nil, nil, err
		}
		columns[c.name] = c
	}
	rows.Close()
	if len(columns) == 0 {
		return nil, nil, fmt.Errorf("table missing in Postgres; apply Postgres migrations first")
	}
	rows, err = tx.Query(ctx, `SELECT a.attname FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		WHERE i.indrelid = $1::regclass AND i.indisprimary
		ORDER BY array_position(i.indkey, a.attnum)`, table)
	if err != nil {
		return nil, nil, err
	}
	var primaryKey []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, nil, err
		}
		primaryKey = append(primaryKey, name)
	}
	rows.Close()
	return columns, primaryKey, rows.Err()
}

func sqliteColumns(ctx context.Context, src *sql.DB, table string) ([]string, error) {
	rows, err := src.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("table missing in SQLite")
	}
	return names, rows.Err()
}

// convert maps a raw SQLite value to the Go value Postgres stores for pgType.
func convert(v any, pgType string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch pgType {
	case "text":
		switch v := v.(type) {
		case string:
			return v, nil
		case []byte:
			return string(v), nil
		case int64:
			return strconv.FormatInt(v, 10), nil
		}
	case "bytea":
		switch v := v.(type) {
		case []byte:
			return v, nil
		case string:
			return []byte(v), nil
		}
	case "bigint":
		switch v := v.(type) {
		case int64:
			return v, nil
		case string:
			return strconv.ParseInt(v, 10, 64)
		}
	case "boolean":
		switch v := v.(type) {
		case bool:
			return v, nil
		case int64:
			return v != 0, nil
		case string:
			return strconv.ParseBool(v)
		}
	case "timestamp with time zone":
		switch v := v.(type) {
		case string:
			return parseTime(v)
		case []byte:
			return parseTime(string(v))
		}
	}
	return nil, fmt.Errorf("unsupported %T value %v for %s", v, v, pgType)
}

// The layouts go-sqlite3 writes and reads, plus SQLite's datetime('now').
var timeLayouts = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04",
	"2006-01-02T15:04",
	"2006-01-02",
}

func parseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	// The channels.feed_updated_at default; the application reads it as never updated.
	if s == "0" || s == "" {
		return time.Time{}, nil
	}
	trimmed := strings.TrimSuffix(s, "Z")
	for _, layout := range timeLayouts {
		if t, err := time.ParseInLocation(layout, trimmed, time.UTC); err == nil {
			// Postgres keeps microseconds; round here so the checksum compares exact values.
			return t.UTC().Round(time.Microsecond), nil
		}
	}
	return time.Time{}, fmt.Errorf("unparseable timestamp %q", s)
}

func hashRow(h interface{ Write([]byte) (int, error) }, row []any) {
	for _, v := range row {
		switch v := v.(type) {
		case nil:
			h.Write([]byte("N"))
		case time.Time:
			fmt.Fprintf(h, "T%d", v.UnixMicro())
		case []byte:
			fmt.Fprintf(h, "B%d:", len(v))
			h.Write(v)
		case string:
			fmt.Fprintf(h, "S%d:", len(v))
			h.Write([]byte(v))
		case int64:
			fmt.Fprintf(h, "I%d", v)
		case int32:
			fmt.Fprintf(h, "I%d", v)
		case bool:
			fmt.Fprintf(h, "L%t", v)
		default:
			fmt.Fprintf(h, "?%T:%v", v, v)
		}
		h.Write([]byte{0})
	}
}
