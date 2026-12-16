package logic

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
)

const cacheTestChannelID = "UCYO_jab_esuFRV4b17AJtAw"
const uploadsID = "UUYO_jab_esuFRV4b17AJtAw"

type cacheChannelStore struct {
	database.ChannelsClient
	channel *models.Channel
	writes  int
}

func (s *cacheChannelStore) GetChannel(context.Context, string, ...string) (*models.Channel, error) {
	if s.channel == nil {
		return nil, sql.ErrNoRows
	}
	result := *s.channel
	return &result, nil
}

func (s *cacheChannelStore) UpsertChannel(_ context.Context, channel *models.Channel) error {
	s.writes++
	copy := *channel
	copy.UpdatedAt = time.Now()
	s.channel = &copy
	return nil
}

func TestCacheChannelRefreshPreservesLocalState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &cacheChannelStore{}
		calls := 0
		fetch := func(_ context.Context, id string) (*youtube.Channel, error) {
			calls++
			if calls == 1 {
				return &youtube.Channel{ID: id, Title: "Original", Description: "Bio", Thumbnail: "avatar"}, nil
			}
			return &youtube.Channel{ID: id, Title: "Renamed"}, nil
		}
		got, cached, err := cacheChannel(t.Context(), store, cacheTestChannelID, fetch)
		if err != nil || cached || got.Title != "Original" || got.UploadsPlaylistID != uploadsID || store.writes != 1 {
			t.Fatalf("initial lookup: %+v cached=%v err=%v writes=%d", got, cached, err, store.writes)
		}
		feedUpdated := time.Now()
		store.channel.FeedUpdatedAt = feedUpdated
		store.channel.UploadsPlaylistID = "" // A record from before playlist backfill.
		for range 2 {
			_, cached, err := cacheChannel(t.Context(), store, cacheTestChannelID, fetch)
			if err != nil || !cached || store.channel.UploadsPlaylistID != uploadsID || calls != 1 || store.writes != 2 {
				t.Fatalf("backfill: %+v calls=%d writes=%d err=%v", store.channel, calls, store.writes, err)
			}
		}
		time.Sleep(7 * 24 * time.Hour)
		got, cached, err = cacheChannel(t.Context(), store, cacheTestChannelID, fetch)
		if err != nil || !cached || got.Title != "Renamed" || got.Description != "Bio" || got.Thumbnail != "avatar" || !got.FeedUpdatedAt.Equal(feedUpdated) || store.writes != 3 {
			t.Fatalf("refresh: %+v cached=%v err=%v writes=%d", got, cached, err, store.writes)
		}
	})
}

func TestCacheChannelRejectsUnusablePublicMetadata(t *testing.T) {
	for _, tc := range []struct {
		name    string
		channel *youtube.Channel
		err     error
	}{
		{"throttled", nil, errors.New("throttled")},
		{"missing title", &youtube.Channel{ID: cacheTestChannelID}, nil},
		{"wrong channel", &youtube.Channel{ID: "UC_x5XG1OV2P6uZZ5FSM9Ttw", Title: "Different"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &cacheChannelStore{}
			fetch := func(context.Context, string) (*youtube.Channel, error) { return tc.channel, tc.err }
			if _, cached, err := cacheChannel(t.Context(), store, cacheTestChannelID, fetch); err == nil || cached || store.writes != 0 {
				t.Fatalf("accepted unusable metadata: cached=%v err=%v writes=%d", cached, err, store.writes)
			}
			store.channel = &models.Channel{ID: cacheTestChannelID, Title: "Stale"}
			got, cached, err := cacheChannel(t.Context(), store, cacheTestChannelID, fetch)
			if err != nil || !cached || got.Title != "Stale" || got.UploadsPlaylistID != uploadsID || store.writes != 0 {
				t.Fatalf("fallback: %+v cached=%v err=%v writes=%d", got, cached, err, store.writes)
			}
		})
	}
}

func TestCacheChannelDoesNotHideCancellationBehindStaleData(t *testing.T) {
	store := &cacheChannelStore{channel: &models.Channel{ID: cacheTestChannelID, Title: "Stale"}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, _, err := cacheChannel(ctx, store, cacheTestChannelID, func(ctx context.Context, _ string) (*youtube.Channel, error) {
		cancel()
		return nil, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || store.writes != 0 {
		t.Fatalf("canceled refresh: err=%v writes=%d", err, store.writes)
	}
}

func TestCacheChannelRejectsInvalidIDBeforeDatabaseOrNetwork(t *testing.T) {
	if _, _, err := cacheChannel(t.Context(), nil, "not-a-channel", nil); err == nil {
		t.Fatal("accepted invalid channel ID")
	}
}
