package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/sqlite"
)

// migrateSQLite copies a stopped SQLite database into the empty, migrated
// Postgres database at DATABASE_URL:
//
//	app migrate-sqlite -from /data/prod
func migrateSQLite(args []string) {
	flags := flag.NewFlagSet("migrate-sqlite", flag.ExitOnError)
	from := flags.String("from", "", "path of the SQLite database file")
	_ = flags.Parse(args)
	url := os.Getenv("DATABASE_URL")
	if *from == "" || url == "" {
		fmt.Fprintln(os.Stderr, "usage: DATABASE_URL=postgres://... app migrate-sqlite -from /data/prod")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	started := time.Now()
	reports, err := sqlite.Import(ctx, *from, url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-sqlite failed, nothing was written: %v\n", err)
		os.Exit(1)
	}
	total := 0
	for _, r := range reports {
		fmt.Printf("%-30s %8d rows  checksum %s\n", r.Table, r.Rows, r.Checksum)
		total += r.Rows
	}
	fmt.Printf("copied %d rows from %d tables in %s; counts and checksums verified\n", total, len(reports), time.Since(started).Round(time.Millisecond))
}
