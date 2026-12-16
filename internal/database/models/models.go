// Package models contains database rows. Laravel maps fields to snake_case
// columns; R holds relations populated separately by the database client.
package models

import (
	"time"

	"github.com/aarondl/null/v9"
)

type AppConfiguration struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Version   int64     `json:"version"`
	Data      []byte    `json:"data"`
}

type User struct {
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Permissions string    `json:"permissions"`
	Username    string    `json:"username"`

	R *UserRelations `db:"-" json:"-"`
}

type UserRelations struct {
	Subscriptions []*Subscription
}

type Setting struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Data      []byte    `json:"data"`
	UserID    string    `json:"user_id"`
}

type Session struct {
	ID           string      `json:"id"`
	CreatedAt    time.Time   `json:"created_at"`
	UpdatedAt    time.Time   `json:"updated_at"`
	UserID       null.String `json:"user_id,omitempty"`
	ConnectionID null.String `json:"connection_id,omitempty"`
	ExpiresAt    time.Time   `json:"expires_at"`
	LastUsed     time.Time   `json:"last_used"`
	Deleted      bool        `json:"deleted"`
	Meta         []byte      `json:"meta"`
}

type Passkey struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Label     string    `json:"label"`
	Data      []byte    `json:"data"`
	UserID    string    `json:"user_id"`
}

type Channel struct {
	ID                string    `json:"id"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	Title             string    `json:"title"`
	Description       string    `json:"description"`
	Thumbnail         string    `json:"thumbnail"`
	FeedUpdatedAt     time.Time `json:"feed_updated_at"`
	UploadsPlaylistID string    `json:"uploads_playlist_id"`

	R *ChannelRelations `db:"-" json:"-"`
}

type ChannelRelations struct {
	PodcastShow   *PodcastShow
	Subscriptions []*Subscription
	Videos        []*Video
}

func (r *ChannelRelations) GetPodcastShow() *PodcastShow {
	if r == nil {
		return nil
	}
	return r.PodcastShow
}

type PodcastShow struct {
	ChannelID    string      `json:"channel_id"`
	CreatedAt    time.Time   `json:"created_at"`
	UpdatedAt    time.Time   `json:"updated_at"`
	FeedURL      string      `json:"feed_url"`
	Etag         null.String `json:"etag,omitempty"`
	LastModified null.String `json:"last_modified,omitempty"`

	R *PodcastShowRelations `db:"-" json:"-"`
}

type PodcastShowRelations struct {
	Channel *Channel
}

type Subscription struct {
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Favorite    bool      `json:"favorite"`
	ChannelID   string    `json:"channel_id"`
	UserID      string    `json:"user_id"`
	VideoFilter string    `json:"video_filter"`

	R *SubscriptionRelations `db:"-" json:"-"`
}

type SubscriptionRelations struct {
	Channel *Channel
	User    *User
}

type Video struct {
	ID          string      `json:"id"`
	CreatedAt   time.Time   `json:"created_at"`
	UpdatedAt   time.Time   `json:"updated_at"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	Duration    int64       `json:"duration"`
	PublishedAt time.Time   `json:"published_at"`
	Private     bool        `json:"private"`
	Type        string      `json:"type"`
	MediaURL    null.String `json:"media_url,omitempty"`
	ChannelID   string      `json:"channel_id"`

	R *VideoRelations `db:"-" json:"-"`
}

type VideoRelations struct {
	Channel *Channel
}

type View struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	UserID    string    `json:"user_id"`
	VideoID   string    `json:"video_id"`
	Progress  int64     `json:"progress"`
	Hidden    null.Bool `json:"hidden,omitempty"`
}

type Playlist struct {
	ID                string      `json:"id"`
	CreatedAt         time.Time   `json:"created_at"`
	UpdatedAt         time.Time   `json:"updated_at"`
	UserID            string      `json:"user_id"`
	Slug              string      `json:"slug"`
	Name              string      `json:"name"`
	System            bool        `json:"system"`
	TTLDays           null.Int64  `json:"ttl_days,omitempty"`
	MaxSize           null.Int64  `json:"max_size,omitempty"`
	Description       string      `json:"description"`
	YoutubePlaylistID null.String `json:"youtube_playlist_id,omitempty"`
}

type PlaylistItem struct {
	ID         string    `json:"id"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	PlaylistID string    `json:"playlist_id"`
	VideoID    string    `json:"video_id"`
	Position   int64     `json:"position"`

	R *PlaylistItemRelations `db:"-" json:"-"`
}

type PlaylistItemRelations struct {
	Video *Video
}

func (*PlaylistItemRelations) NewStruct() *PlaylistItemRelations {
	return &PlaylistItemRelations{}
}

type YoutubeSyncAccount struct {
	ID                       string      `json:"id"`
	CreatedAt                time.Time   `json:"created_at"`
	UpdatedAt                time.Time   `json:"updated_at"`
	UserID                   string      `json:"user_id"`
	RefreshTokenEnc          []byte      `json:"refresh_token_enc"`
	EncSecretHash            string      `json:"enc_secret_hash"`
	PlaylistID               null.String `json:"playlist_id,omitempty"`
	SyncEnabled              bool        `json:"sync_enabled"`
	LastFeedVideoPublishedAt null.Time   `json:"last_feed_video_published_at,omitempty"`
	LastSyncedAt             null.Time   `json:"last_synced_at,omitempty"`
	LastSyncAttemptAt        null.Time   `json:"last_sync_attempt_at,omitempty"`
	LastError                string      `json:"last_error"`
}

type YoutubeSyncTarget struct {
	AccountID     string    `json:"account_id"`
	SourceID      string    `json:"source_id"`
	PlaylistID    string    `json:"playlist_id"`
	Title         string    `json:"title"`
	Description   string    `json:"description"`
	LastAttemptAt time.Time `json:"last_attempt_at"`
}
