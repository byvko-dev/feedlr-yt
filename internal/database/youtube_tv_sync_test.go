package database

import (
	"context"
	"fmt"
	"testing"
)

func TestTVSyncAccountListingCanReadCompleteWorkerSet(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	for i := range 105 {
		id := fmt.Sprintf("user-%03d", i)
		if _, err := c.CreateUser(ctx, id, id); err != nil {
			t.Fatal(err)
		}
		if err := c.UpsertYouTubeTVSyncCredentials(ctx, id, id, "TV", []byte("encrypted"), "hash"); err != nil {
			t.Fatal(err)
		}
	}
	for limit, want := range map[int]int{100: 100, 0: 105} {
		accounts, err := c.ListEnabledYouTubeTVSyncAccounts(ctx, limit)
		if err != nil || len(accounts) != want {
			t.Fatalf("limit=%d: got %d, want %d: %v", limit, len(accounts), want, err)
		}
	}
	if err := c.SetYouTubeTVSyncAccountEnabled(ctx, "user-000", false); err != nil {
		t.Fatal(err)
	}
	accounts, err := c.ListEnabledYouTubeTVSyncAccounts(ctx, 0)
	if err != nil || len(accounts) != 104 {
		t.Fatalf("disabled account retained: %d, %v", len(accounts), err)
	}
}
