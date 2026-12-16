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

func TestTVMetadataImportPreservesLatestProgressAndFinalEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		is := is.New(t)
		h := newTVPlaybackHarness(t, 0)
		delete(h.store.videos, tvVideo)
		delete(h.store.views, "user:"+tvVideo)
		m := newTVMetadataImporter(h.store, nil, h.service.persistTVProgress)
		h.service.metadata = m
		defer h.service.Shutdown()
		release := make(chan struct{})
		var calls atomic.Int32
		m.fetchVideo = func(ctx context.Context, id string) (*youtube.VideoDetails, error) {
			calls.Add(1)
			select {
			case <-release:
				return testTVVideo(id), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		m.fetchChannel = func(_ context.Context, id string) (*youtube.Channel, error) {
			return &youtube.Channel{ID: id, Title: "Public channel", Thumbnail: "avatar"}, nil
		}
		h.playing(120)
		synctest.Wait()
		is.Equal(calls.Load(), int32(1))
		h.playing(30)
		is.True(m.queue(h.ctx, "second-user", tvVideo, 80, false))
		h.event("onStateChange", map[string]any{"currentTime": 35, "state": "0"})
		is.Equal(h.runtime.currentVideo(), "")
		h.cancel() // The final observation must outlive the Lounge session.
		close(release)
		m.tasks.Wait()
		is.Equal(calls.Load(), int32(1))
		h.expectProgress(35)
		is.Equal(h.store.views["second-user:"+tvVideo].Progress, int64(80))
		channel := h.store.channels[testTVVideo(tvVideo).ChannelID]
		is.Equal(channel.Title, "Public channel")
		is.Equal(channel.Thumbnail, "avatar")
	})
}

func TestTVMetadataChannelFailureFallsBackAndBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		is := is.New(t)
		store := newTVMetadataTestStore()
		m := newTVMetadataImporter(store, nil, nil)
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

func TestTVMetadataVideoRetriesAndCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		is := is.New(t)
		store := newTVMetadataTestStore()
		s := &YouTubeTVSyncService{db: store}
		var writes []int
		m := newTVMetadataImporter(store, nil, func(ctx context.Context, user, id string, second int) error {
			writes = append(writes, second)
			if len(writes) == 1 {
				return errors.New("database unavailable")
			}
			return s.persistTVProgress(ctx, user, id, second)
		})
		defer m.shutdown()
		start := time.Now()
		var attempts []time.Duration
		m.fetchVideo = func(_ context.Context, id string) (*youtube.VideoDetails, error) {
			attempts = append(attempts, time.Since(start))
			switch len(attempts) {
			case 1:
				return nil, errors.New("player unavailable")
			case 2:
				return testTVVideo("wrong-id"), nil
			case 3:
				v := testTVVideo(id)
				v.Type = youtube.VideoTypePrivate
				return v, nil
			}
			return testTVVideo(id), nil
		}
		m.fetchChannel = func(context.Context, string) (*youtube.Channel, error) { return nil, errors.New("unavailable") }
		is.True(m.queue(t.Context(), "user", "video", 20, false))
		m.tasks.Wait()
		is.Equal(attempts, []time.Duration{0, 2 * time.Second, 12 * time.Second})
		is.True(len(writes) == 0 && len(store.videos) == 0 && len(store.channels) == 0)
		time.Sleep(59 * time.Second)
		is.True(!m.queue(t.Context(), "user", "video", 30, false))
		time.Sleep(time.Second)
		is.True(m.queue(t.Context(), "user", "video", 42, false))
		m.tasks.Wait()
		is.Equal(writes, []int{42, 42})
		is.Equal(store.views["user:video"].Progress, int64(42))
	})
}

func TestTVMetadataSharesChannelFetchAcrossVideos(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newTVMetadataTestStore()
		m := newTVMetadataImporter(store, nil, nil)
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

func TestTVMetadataShutdownCancelsAndJoinsImports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newTVMetadataTestStore()
		s := &YouTubeTVSyncService{db: store}
		s.metadata = newTVMetadataImporter(store, nil, s.persistTVProgress)
		started := make(chan struct{})
		s.metadata.fetchVideo = func(ctx context.Context, id string) (*youtube.VideoDetails, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		is.New(t).True(s.metadata.queue(t.Context(), "viewer", "video", 10, false))
		<-started
		s.Shutdown()
		if len(s.metadata.jobs) != 0 || s.metadata.queue(t.Context(), "viewer", "another-video", 10, false) {
			t.Fatal("shutdown left imports running or accepted new work")
		}
	})
}
