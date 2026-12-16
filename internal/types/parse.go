package types

import (
	"fmt"

	"github.com/cufee/feedlr-yt/internal/api/youtube"
	"github.com/cufee/feedlr-yt/internal/database/models"
)

func VideoModelToProps(video *models.Video, channel ChannelProps) VideoProps {
	videoType := youtube.VideoType(video.Type)
	props := VideoProps{
		Video: youtube.Video{
			Type:        videoType,
			ID:          video.ID,
			Title:       NormalizeVideoTitle(video.Title, videoType, video.ID),
			Duration:    int(video.Duration),
			Description: video.Description,
		},
		PublishedAt: video.PublishedAt,
		CreatedAt:   video.CreatedAt,
		Channel:     channel,
	}

	if videoType == youtube.VideoTypePodcastEpisode {
		// Podcast episodes use the show artwork instead of a video thumbnail.
		props.Video.Thumbnail = channel.Thumbnail
		props.StreamURL = "/media/stream/" + video.ID
	} else {
		props.Video.Thumbnail = fmt.Sprintf("https://i.ytimg.com/vi/%s/0.jpg", video.ID)
	}

	return props
}

func ChannelModelToProps(channel *models.Channel) ChannelProps {
	props := ChannelProps{
		Channel: youtube.Channel{
			ID:          channel.ID,
			Title:       channel.Title,
			Thumbnail:   channel.Thumbnail,
			Description: channel.Description,
		},
		FeedUpdatedAt: channel.FeedUpdatedAt,
		IsPodcast:     channel.PodcastShow != nil,
	}
	if channel.PodcastShow != nil {
		props.FeedURL = channel.PodcastShow.FeedURL
	}
	return props
}
