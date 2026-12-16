// Package models defines Feedlr's rows and their Laravel relationships.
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

	PodcastShow *PodcastShow `model:"has_one" json:"-"`
}

type PodcastShow struct {
	ID           string      `db:"channel_id" json:"channel_id"`
	CreatedAt    time.Time   `json:"created_at"`
	UpdatedAt    time.Time   `json:"updated_at"`
	FeedURL      string      `json:"feed_url"`
	Etag         null.String `json:"etag,omitempty"`
	LastModified null.String `json:"last_modified,omitempty"`
}

type Subscription struct {
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Favorite    bool      `json:"favorite"`
	ChannelID   string    `json:"channel_id"`
	UserID      string    `json:"user_id"`
	VideoFilter string    `db:",default" json:"video_filter"`

	Channel *Channel `model:"belongs_to" json:"-"`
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

	Channel *Channel `model:"belongs_to" json:"-"`
}

type View struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	UserID    string    `json:"user_id"`
	VideoID   string    `json:"video_id"`
	Progress  int64     `json:"progress"`
	Hidden    null.Bool `json:"hidden,omitempty"`

	Video *Video `model:"belongs_to" json:"-"`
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

	Items []PlaylistItem `model:"has_many" json:"-"`
}

type PlaylistSummary struct {
	ID                string
	Name              string
	Description       string
	Slug              string
	VideoCount        int
	Progress          int
	ThumbnailVideoID  string
	YouTubePlaylistID string `db:"youtube_playlist_id"`
	UpdatedAt         time.Time
}

type PlaylistItem struct {
	ID         string    `json:"id"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	PlaylistID string    `json:"playlist_id"`
	VideoID    string    `json:"video_id"`
	Position   int64     `json:"position"`

	Video *Video `model:"belongs_to" json:"-"`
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
