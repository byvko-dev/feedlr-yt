// Package dbtest gives each test its own migrated Postgres database on the
// server named by FEEDLR_TEST_DATABASE_URL, such as
// postgres://feedlr:dev@127.0.0.1:55432/feedlr?sslmode=disable.
package dbtest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

const envURL = "FEEDLR_TEST_DATABASE_URL"

var (
	templateOnce sync.Once
	templateName string
	templateErr  error
)

// URL returns the connection URL of a new, migrated database that is dropped
// when the test ends. Without FEEDLR_TEST_DATABASE_URL the test is skipped,
// except in CI, where it fails.
func URL(t testing.TB) string {
	t.Helper()
	base := os.Getenv(envURL)
	if base == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is required in CI", envURL)
		}
		t.Skipf("%s is not set", envURL)
	}
	templateOnce.Do(func() { templateName, templateErr = ensureTemplate(base) })
	if templateErr != nil {
		t.Fatalf("prepare template database: %v", templateErr)
	}

	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "feedlr_test_" + randomSuffix()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for attempt := 0; ; attempt++ {
		_, err = admin.ExecContext(ctx, fmt.Sprintf(`CREATE DATABASE %q TEMPLATE %q`, name, templateName))
		// Another package may be copying the template at the same moment.
		if err == nil || attempt == 20 || !strings.Contains(err.Error(), "being accessed by other users") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		admin, err := sql.Open("pgx", base)
		if err != nil {
			return
		}
		defer admin.Close()
		_, _ = admin.Exec(fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, name))
	})
	return withDatabase(base, name)
}

// MigrationsDir is the directory of Postgres migrations applied to every test database.
func MigrationsDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "migrations")
}

// ensureTemplate creates a template database named after the migration
// contents once per server, so later test processes reuse it.
func ensureTemplate(base string) (string, error) {
	files, err := filepath.Glob(filepath.Join(MigrationsDir(), "*.sql"))
	if err != nil || len(files) == 0 {
		return "", fmt.Errorf("find migrations: %v", err)
	}
	sort.Strings(files)
	hash := sha256.New()
	var scripts []string
	for _, f := range files {
		content, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		hash.Write(content)
		scripts = append(scripts, string(content))
	}
	name := "feedlr_template_" + hex.EncodeToString(hash.Sum(nil))[:12]

	admin, err := sql.Open("pgx", base)
	if err != nil {
		return "", err
	}
	defer admin.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := admin.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	// Serialize template creation across concurrently running test packages.
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended('feedlr_dbtest_template', 0))`); err != nil {
		return "", err
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtextextended('feedlr_dbtest_template', 0))`)
	var ready bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1 AND datistemplate)`, name).Scan(&ready); err != nil {
		return "", err
	}
	if ready {
		return name, nil
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %q`, name)); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`CREATE DATABASE %q`, name)); err != nil {
		return "", err
	}
	template, err := sql.Open("pgx", withDatabase(base, name))
	if err != nil {
		return "", err
	}
	for i, script := range scripts {
		if _, err := template.ExecContext(ctx, script); err != nil {
			template.Close()
			return "", fmt.Errorf("apply %s: %w", filepath.Base(files[i]), err)
		}
	}
	template.Close()
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`ALTER DATABASE %q WITH IS_TEMPLATE true`, name)); err != nil {
		return "", err
	}
	return name, nil
}

func withDatabase(base, name string) string {
	u, err := url.Parse(base)
	if err != nil {
		panic(err)
	}
	u.Path = "/" + name
	return u.String()
}

func randomSuffix() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
