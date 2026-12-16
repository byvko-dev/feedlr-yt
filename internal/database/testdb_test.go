package database

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/jackc/pgx/v5/pgconn"
)

// newTestClients connects count separate clients, standing in for replicas,
// to one new migrated database.
func newTestClients(t testing.TB, count int) []*postgresClient {
	t.Helper()
	url := dbtest.URL(t)
	clients := make([]*postgresClient, count)
	for i := range clients {
		client, err := NewPostgresClient(url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		clients[i] = client.(*postgresClient)
	}
	return clients
}

func newTestClient(t testing.TB) *postgresClient {
	t.Helper()
	return newTestClients(t, 1)[0]
}

func requireConstraint(t *testing.T, err error, name string) {
	t.Helper()
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.ConstraintName != name {
		t.Fatalf("expected violation of %s, got %v", name, err)
	}
}

// A refused claim must return false without a database error.
func wantResult(t *testing.T, want bool) func(bool, error) {
	return func(got bool, err error) {
		t.Helper()
		if err != nil || got != want {
			t.Fatalf("got (%v, %v), want (%v, nil)", got, err, want)
		}
	}
}

// Release all callers together and collect results before asserting on the test goroutine.
func concurrently[T any](t *testing.T, n int, run func(int) (T, error)) []T {
	t.Helper()
	results, errs := make([]T, n), make([]error, n)
	var ready, wg sync.WaitGroup
	ready.Add(n)
	for i := range n {
		wg.Go(func() {
			ready.Done()
			ready.Wait()
			results[i], errs[i] = run(i)
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	return results
}

// A checked-out connection need not have reached the lock yet. Only the two
// participants use this test database, so any blocked backend is our waiter.
func waitForBlockedQuery(t *testing.T, c *postgresClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		var blocked bool
		err := c.conn.SelectOneInto(ctx, &blocked, `SELECT EXISTS (
			SELECT FROM pg_stat_activity WHERE datname = current_database()
			AND cardinality(pg_blocking_pids(pid)) > 0)`)
		if err != nil {
			t.Fatalf("waiting for PostgreSQL lock contention: %v", err)
		}
		if blocked {
			return
		}
	}
}
