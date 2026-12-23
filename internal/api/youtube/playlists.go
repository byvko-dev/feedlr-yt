package youtube

import (
	"context"
	"slices"
	"time"

	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	"google.golang.org/api/youtube/v3"
)

func (c *Client) GetPlaylistVideosContext(ctx context.Context, playlistId string, uploadedAfter time.Time, limit int, skipVideoIds ...string) ([]Video, error) {
	if playlistId == "" {
		return nil, errors.New("playlist id cannot be blank")
	}
	if limit < 1 {
		limit = 3
	}

	res, err := c.service.PlaylistItems.List([]string{"id", "snippet"}).PlaylistId(playlistId).MaxResults(50).Context(ctx).Do()
	c.recorder.ObserveYouTubeAPICall("data_v3", "list_playlist_items", err)
	if err != nil {
		return nil, errors.Wrap(err, "playlist items failed")
	}

	// A failed lookup must not cancel other videos in this upload batch.
	var group errgroup.Group
	group.SetLimit(5)
	videoDetails := make(chan Video, len(res.Items))
	for _, item := range res.Items {
		if ctx.Err() != nil || len(videoDetails) > limit+1 {
			break
		}
		if item == nil || item.Snippet == nil || item.Snippet.ResourceId == nil || playlistItemLikelyShort(item) {
			continue
		}
		id := item.Snippet.ResourceId.VideoId
		publishedAt, _ := time.Parse(time.RFC3339, item.Snippet.PublishedAt)
		if id == "" || slices.Contains(skipVideoIds, id) || publishedAt.Before(uploadedAfter) {
			continue
		}

		group.Go(func() error {
			details, err := c.GetVideoPlayerDetailsContext(ctx, id)
			if err != nil {
				return err
			}
			if details == nil || details.isShort() || details.Type == VideoTypeFailed || details.Type == VideoTypePrivate {
				return nil
			}

			details.Title = item.Snippet.Title
			details.Description = item.Snippet.Description
			details.PublishedAt = publishedAt
			videoDetails <- details.Video
			return nil
		})
	}

	err = group.Wait()
	if ctx.Err() != nil {
		c.recorder.ObserveYouTubeAPICall("data_v3", "playlist_video_details_batch", ctx.Err())
		return nil, ctx.Err()
	}
	c.recorder.ObserveYouTubeAPICall("data_v3", "playlist_video_details_batch", err)
	close(videoDetails)

	var videos []Video
	for item := range videoDetails {
		videos = append(videos, item)
	}

	// Keep the latest entries and return them oldest first for the cache.
	slices.SortFunc(videos, func(a, b Video) int {
		return a.PublishedAt.Compare(b.PublishedAt)
	})
	if len(videos) > limit {
		videos = videos[len(videos)-limit:]
	}
	return videos, err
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

func playlistItemLikelyShort(item *youtube.PlaylistItem) bool {
	if item == nil || item.Snippet == nil {
		return false
	}
	if looksLikeShortsMetadata(item.Snippet.Title, item.Snippet.Description) {
		return true
	}
	return thumbnailDetailsPortrait(item.Snippet.Thumbnails)
}

func thumbnailDetailsPortrait(details *youtube.ThumbnailDetails) bool {
	if details == nil {
		return false
	}
	thumbnails := []*youtube.Thumbnail{
		details.Default,
		details.Medium,
		details.High,
		details.Standard,
		details.Maxres,
	}
	for _, thumbnail := range thumbnails {
		if thumbnail == nil {
			continue
		}
		if thumbnail.Width > 0 && thumbnail.Height > 0 && thumbnail.Width < thumbnail.Height {
			return true
		}
	}
	return false
}
