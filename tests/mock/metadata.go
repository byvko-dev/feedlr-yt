package mock

import (
	"context"

	"github.com/cufee/feedlr-yt/internal/api/youtube/core"
)

type Metadata struct {
	GetVideo   func(context.Context, string) (core.Video, error)
	GetChannel func(context.Context, string) (core.Channel, error)
}

func (m Metadata) Video(ctx context.Context, id string) (core.Video, error) {
	return m.GetVideo(ctx, id)
}

func (m Metadata) Channel(ctx context.Context, id string) (core.Channel, error) {
	return m.GetChannel(ctx, id)
}
