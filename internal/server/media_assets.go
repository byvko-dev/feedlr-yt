package server

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database"
	"go.laravel.com/web"
)

const thumbnailCacheControl = "public, max-age=3600, s-maxage=604800, stale-while-revalidate=86400"
const thumbnailEdgeCacheControl = "public, max-age=604800, stale-while-revalidate=86400"

func (m *Media) image(r *web.Request, imageURL string) *web.Response {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, imageURL, nil)
	if err != nil {
		return mediaStatus(http.StatusBadGateway)
	}
	response, err := m.http.Do(req)
	if err != nil {
		return mediaStatus(http.StatusBadGateway)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return mediaStatus(http.StatusNotFound)
	}
	const maxImageBytes = 10 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxImageBytes+1))
	if err != nil || len(data) > maxImageBytes {
		return mediaStatus(http.StatusBadGateway)
	}
	contentType, _, _ := strings.Cut(response.Header.Get("Content-Type"), ";")
	if !strings.HasPrefix(contentType, "image/") {
		return mediaStatus(http.StatusBadGateway)
	}
	res := &web.Response{Status: http.StatusOK, Body: data, Header: make(http.Header)}
	return res.WithHeader("Content-Type", contentType).
		WithHeader("X-Content-Type-Options", "nosniff").
		WithHeader("Cache-Control", thumbnailCacheControl).
		WithHeader("CDN-Cache-Control", thumbnailEdgeCacheControl).
		WithHeader("Cloudflare-CDN-Cache-Control", thumbnailEdgeCacheControl)
}

func videoThumbnailFile(variant string) (string, bool) {
	switch variant {
	case "0", "default":
		return "0.jpg", true
	case "sddefault", "hqdefault", "maxresdefault":
		return variant + ".jpg", true
	default:
		return "", false
	}
}

func (m *Media) videoThumbnail(r *web.Request) *web.Response {
	id := strings.TrimSpace(r.PathValue("id"))
	video, err := m.db.GetVideoByID(r.Context(), id, database.Video.WithChannel())
	if err != nil {
		if database.IsErrNotFound(err) {
			return mediaStatus(http.StatusNotFound)
		}
		return mediaStatus(http.StatusInternalServerError)
	}
	if youtube.VideoType(video.Type) == youtube.VideoTypePodcastEpisode {
		if video.R == nil || video.R.Channel == nil || video.R.Channel.Thumbnail == "" {
			return mediaStatus(http.StatusNotFound)
		}
		return m.image(r, video.R.Channel.Thumbnail)
	}
	file, ok := videoThumbnailFile(r.PathValue("variant"))
	if !ok {
		return mediaStatus(http.StatusBadRequest)
	}
	return m.image(r, fmt.Sprintf("https://i.ytimg.com/vi/%s/%s", id, file))
}

func (m *Media) channelThumbnail(r *web.Request) *web.Response {
	channel, err := m.db.GetChannel(r.Context(), r.PathValue("id"))
	if err != nil {
		if database.IsErrNotFound(err) {
			return mediaStatus(http.StatusNotFound)
		}
		return mediaStatus(http.StatusInternalServerError)
	}
	if channel.Thumbnail == "" {
		return mediaStatus(http.StatusNotFound)
	}
	return m.image(r, channel.Thumbnail)
}

// Redirecting the enclosure keeps rotating upstream URLs out of the JSON
// contract. Browsers retain Range/HEAD semantics when following this hop.
func (m *Media) stream(r *web.Request) *web.Response {
	video, err := m.db.GetVideoByID(r.Context(), r.PathValue("id"))
	if err != nil {
		if database.IsErrNotFound(err) {
			return mediaStatus(http.StatusNotFound)
		}
		return mediaStatus(http.StatusInternalServerError)
	}
	if youtube.VideoType(video.Type) != youtube.VideoTypePodcastEpisode || !video.MediaURL.Valid {
		return mediaStatus(http.StatusNotFound)
	}
	return web.Redirect(video.MediaURL.String).WithHeader("Cache-Control", "public, max-age=300")
}
