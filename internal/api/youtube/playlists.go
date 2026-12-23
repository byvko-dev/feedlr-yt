package youtube

import (
	"cmp"
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
)

func (c *Client) GetPlaylistVideosContext(ctx context.Context, playlistId string, uploadedAfter time.Time, limit int, skipVideoIds ...string) ([]Video, error) {
	videos, _, err := c.GetChannelUploads(ctx, playlistId, uploadedAfter, limit, skipVideoIds, nil)
	return videos, err
}

// GetChannelUploads returns feed entries and cache-only metadata separately.
// A Short or restricted video must not consume a slot in the feed.
func (c *Client) GetChannelUploads(ctx context.Context, playlistId string, uploadedAfter time.Time, limit int, skip, retry []string) ([]Video, []Video, error) {
	if playlistId == "" {
		return nil, nil, errors.New("playlist id cannot be blank")
	}
	if limit < 1 {
		limit = 3
	}

	res, err := c.service.PlaylistItems.List([]string{"id", "snippet"}).PlaylistId(playlistId).MaxResults(50).Context(ctx).Do()
	c.recorder.ObserveYouTubeAPICall("data_v3", "list_playlist_items", err)
	if err != nil {
		return nil, nil, errors.Wrap(err, "playlist items failed")
	}

	// A failed lookup must not cancel other videos in this upload batch.
	batch, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	videoDetails := make(chan Video, len(res.Items))
	cacheOnly := make(chan Video, len(res.Items))
	load := func(ctx context.Context, recheck bool) error {
		var group errgroup.Group
		group.SetLimit(5)
		for _, item := range res.Items {
			if ctx.Err() != nil || len(videoDetails) > limit+1 {
				break
			}
			if item == nil || item.Snippet == nil || item.Snippet.ResourceId == nil {
				continue
			}
			id := item.Snippet.ResourceId.VideoId
			if id == "" || slices.Contains(skip, id) || slices.Contains(retry, id) != recheck {
				continue
			}
			publishedAt, _ := time.Parse(time.RFC3339, item.Snippet.PublishedAt)
			if !recheck && publishedAt.Before(uploadedAfter) {
				continue
			}
			group.Go(func() error {
				details, err := c.GetVideoPlayerDetailsContext(ctx, id)
				title := strings.TrimSpace(item.Snippet.Title)
				if errors.Is(err, ErrUnavailable) || (errors.Is(err, errIncompleteVideo) && title != "") {
					// A playlist title lets us recheck this upload without holding back the batch.
					if title != "" && !recheck {
						cacheOnly <- Video{ID: id, Type: VideoTypeFailed, Title: title, PublishedAt: publishedAt}
					}
					return nil
				}
				if err != nil {
					return err
				}
				if details.Type == VideoTypePrivate || (recheck && details.Type == VideoTypeFailed) {
					return nil
				}
				details.Description = cmp.Or(details.Description, item.Snippet.Description)
				if !publishedAt.IsZero() {
					details.PublishedAt = publishedAt
				}
				if details.Type == VideoTypeFailed || details.Type == VideoTypeShort {
					cacheOnly <- details.Video
				} else {
					videoDetails <- details.Video
				}
				return nil
			})
		}
		return cmp.Or(group.Wait(), ctx.Err())
	}

	err = load(batch, false)
	c.recorder.ObserveYouTubeAPICall("data_v3", "playlist_video_details_batch", err)
	// Rechecks stay eligible regardless of the cutoff. Give new uploads priority.
	fresh := len(videoDetails)
	if len(retry) > 0 && fresh < limit && batch.Err() == nil {
		// A short deadline must not always exclude the same tail of the playlist.
		rand.Shuffle(len(res.Items), func(i, j int) { res.Items[i], res.Items[j] = res.Items[j], res.Items[i] })
		recheck, cancel := context.WithTimeout(batch, 5*time.Second)
		recheckErr := load(recheck, true)
		cancel()
		c.recorder.ObserveYouTubeAPICall("data_v3", "playlist_video_rechecks", recheckErr)
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	close(videoDetails)
	close(cacheOnly)

	var videos, hidden []Video
	for item := range videoDetails {
		videos = append(videos, item)
	}
	for item := range cacheOnly {
		hidden = append(hidden, item)
	}

	byDate := func(a, b Video) int {
		return cmp.Or(a.PublishedAt.Compare(b.PublishedAt), cmp.Compare(a.ID, b.ID))
	}
	if fresh < limit && len(videos) > limit {
		// Only trim rechecks: the cutoff can make a dropped first-pass item unreachable.
		slices.SortFunc(videos[fresh:], byDate)
		videos = slices.Delete(videos, fresh, fresh+len(videos)-limit)
	}
	slices.SortFunc(videos, byDate)
	if len(videos) > limit {
		videos = videos[len(videos)-limit:]
	}
	return videos, hidden, err
}

// GetPlaylistMetadataContext returns the title and description for a YouTube playlist.
func (c *Client) GetPlaylistMetadataContext(ctx context.Context, playlistID string) (string, string, error) {
	res, err := c.service.Playlists.List([]string{"snippet"}).Id(playlistID).MaxResults(1).Context(ctx).Do()
	c.recorder.ObserveYouTubeAPICall("data_v3", "get_playlist_metadata", err)
	if err != nil {
		return "", "", errors.Wrap(err, "playlists list failed")
	}
	if len(res.Items) == 0 || res.Items[0] == nil || res.Items[0].Snippet == nil {
		return "", "", errors.New("playlist not found")
	}
	return res.Items[0].Snippet.Title, res.Items[0].Snippet.Description, nil
}

// GetAllPlaylistVideoIDsContext returns up to maxVideos IDs in playlist order.
func (c *Client) GetAllPlaylistVideoIDsContext(ctx context.Context, playlistID string, maxVideos int) ([]string, error) {
	if playlistID == "" {
		return nil, errors.New("playlist id cannot be blank")
	}
	if maxVideos <= 0 {
		maxVideos = 500
	}

	var videoIDs []string
	pageToken := ""

	for {
		req := c.service.PlaylistItems.List([]string{"snippet"}).
			PlaylistId(playlistID).
			MaxResults(50)
		if pageToken != "" {
			req = req.PageToken(pageToken)
		}

		res, err := req.Context(ctx).Do()
		c.recorder.ObserveYouTubeAPICall("data_v3", "list_playlist_items_import", err)
		if err != nil {
			return videoIDs, errors.Wrap(err, "playlist items list failed")
		}

		for _, item := range res.Items {
			if item == nil || item.Snippet == nil || item.Snippet.ResourceId == nil {
				continue
			}
			videoIDs = append(videoIDs, item.Snippet.ResourceId.VideoId)
			if len(videoIDs) >= maxVideos {
				return videoIDs, nil
			}
		}

		pageToken = res.NextPageToken
		if pageToken == "" {
			break
		}
	}

	return videoIDs, nil
}
