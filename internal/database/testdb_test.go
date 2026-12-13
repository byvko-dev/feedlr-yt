package database

import (
	"testing"

	"github.com/cufee/feedlr-yt/internal/database/dbtest"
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
