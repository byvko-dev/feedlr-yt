package logic

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

type tvMetadataTestStore struct {
	*mockTVSyncStore
	database.VideosClient
	database.ChannelsClient
	database.TVProgressClient
	metadataMu sync.Mutex
	videos     map[string]*models.Video
	channels   map[string]*models.Channel
	views      map[string]*models.View
}

func newTVMetadataTestStore() *tvMetadataTestStore {
	return &tvMetadataTestStore{mockTVSyncStore: &mockTVSyncStore{}, videos: make(map[string]*models.Video), channels: make(map[string]*models.Channel), views: make(map[string]*models.View)}
}

func (s *tvMetadataTestStore) GetVideoByID(_ context.Context, id string, _ ...string) (*models.Video, error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if v := s.videos[id]; v != nil {
		copy := *v
		return &copy, nil
	}
	return nil, sql.ErrNoRows
}

func (s *tvMetadataTestStore) UpsertVideos(_ context.Context, videos ...*models.Video) error {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	for _, v := range videos {
		if s.channels[v.ChannelID] == nil {
			return errors.New("FOREIGN KEY constraint failed")
		}
		copy := *v
		s.videos[v.ID] = &copy
	}
	return nil
}

func (s *tvMetadataTestStore) GetChannel(_ context.Context, id string, _ ...string) (*models.Channel, error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if c := s.channels[id]; c != nil {
		copy := *c
		return &copy, nil
	}
	return nil, sql.ErrNoRows
}

func (s *tvMetadataTestStore) UpsertChannel(_ context.Context, channel *models.Channel) error {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	copy := *channel
	s.channels[channel.ID] = &copy
	return nil
}

func (s *tvMetadataTestStore) GetUserViews(_ context.Context, user string, ids ...string) ([]*models.View, error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	var views []*models.View
	for _, id := range ids {
		if v := s.views[user+":"+id]; v != nil {
			copy := *v
			views = append(views, &copy)
		}
	}
	return views, nil
}

func (s *tvMetadataTestStore) PatchViewState(_ context.Context, userID, videoID string, patch database.ViewStatePatch) (database.ViewState, error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if s.videos[videoID] == nil {
		return database.ViewState{}, sql.ErrNoRows
	}
	if patch.Hidden != nil || patch.Progress == nil {
		return database.ViewState{}, errors.New("expected a progress-only patch")
	}
	s.views[userID+":"+videoID] = &models.View{UserID: userID, VideoID: videoID, Progress: int64(*patch.Progress)}
	return database.ViewState{Progress: *patch.Progress}, nil
}

func testTVVideo(id string) *youtube.VideoDetails {
	return &youtube.VideoDetails{Video: youtube.Video{ID: id, Title: "Video title", Type: youtube.VideoTypeVideo}, ChannelID: "UCYO_jab_esuFRV4b17AJtAw", ChannelTitle: "Channel name", Duration: 300}
}

func TestTVMetadataChannelFailureFallsBackAndBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		is := is.New(t)
		store := newTVMetadataTestStore()
		m := newTVMetadataImporter(store, nil)
		var channelCalls int
		m.fetchVideo = func(_ context.Context, id string) (*youtube.VideoDetails, error) { return testTVVideo(id), nil }
		m.fetchChannel = func(context.Context, string) (*youtube.Channel, error) {
			channelCalls++
			return nil, errors.New("HTTP 429")
		}
		is.NoErr(m.ensureVideo(t.Context(), "first"))
		time.Sleep(59 * time.Second)
		is.NoErr(m.ensureVideo(t.Context(), "second"))
		is.Equal(channelCalls, 1)
		channel, err := store.GetChannel(t.Context(), testTVVideo("first").ChannelID)
		is.NoErr(err)
		is.Equal(channel.Title, "Channel name")
		channel.UploadsPlaylistID = "existing-playlist"
		channel.FeedUpdatedAt = time.Now().UTC()
		time.Sleep(time.Second)
		m.fetchChannel = func(ctx context.Context, id string) (*youtube.Channel, error) {
			// Another importer refreshed the feed during the request.
			is.NoErr(store.UpsertChannel(ctx, channel))
			return &youtube.Channel{ID: id, Title: "Enriched", Thumbnail: "avatar"}, nil
		}
		is.NoErr(m.ensureVideo(t.Context(), "third"))
		enriched := store.channels[channel.ID]
		is.Equal(enriched.Title, "Enriched")
		is.Equal(enriched.UploadsPlaylistID, channel.UploadsPlaylistID)
		is.Equal(enriched.FeedUpdatedAt, channel.FeedUpdatedAt)
	})
}

func TestTVMetadataRejectsPrivateOrMismatchedVideo(t *testing.T) {
	store := newTVMetadataTestStore()
	m := newTVMetadataImporter(store, nil)
	private := testTVVideo(tvVideo)
	private.Type = youtube.VideoTypePrivate
	for _, video := range []*youtube.VideoDetails{private, testTVVideo("wrong-id")} {
		m.fetchVideo = func(context.Context, string) (*youtube.VideoDetails, error) { return video, nil }
		if m.ensureVideo(t.Context(), tvVideo) == nil || len(store.videos)+len(store.channels) != 0 {
			t.Fatal("unexpected metadata import")
		}
	}
}

func TestTVMetadataSharesChannelFetchAcrossVideos(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newTVMetadataTestStore()
		m := newTVMetadataImporter(store, nil)
		var videos, channels atomic.Int32
		m.fetchVideo = func(_ context.Context, id string) (*youtube.VideoDetails, error) {
			videos.Add(1)
			return testTVVideo(id), nil
		}
		m.fetchChannel = func(_ context.Context, id string) (*youtube.Channel, error) {
			channels.Add(1)
			time.Sleep(time.Second) // Keep the fetch in flight until the other imports join.
			return &youtube.Channel{ID: id, Title: "Shared", Thumbnail: "avatar"}, nil
		}
		var wg sync.WaitGroup
		for _, id := range []string{"first", "second", "third"} {
			wg.Go(func() {
				if err := m.ensureVideo(t.Context(), id); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		is := is.New(t)
		is.NoErr(m.ensureVideo(t.Context(), "first"))  // Cached video.
		is.NoErr(m.ensureVideo(t.Context(), "fourth")) // Cached channel.
		is.Equal(videos.Load(), int32(4))
		is.Equal(channels.Load(), int32(1))
		is.Equal(len(store.videos), 4)
	})
}
