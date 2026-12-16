package database

import (
	"context"
	"database/sql"

	"github.com/lucsky/cuid"
	"go.laravel.com/db"
	"go.laravel.com/db/postgres"
)

type Client interface {
	FrontendStateClient
	SessionsClient

	ChannelsClient
	VideosClient
	ViewsClient

	PodcastShowsClient
	PodcastSegmentsClient
	PodcastProcessingClient

	UsersClient
	SettingsClient
	SubscriptionsClient

	PlaylistsClient

	ConfigurationClient
	YouTubeSyncClient
	YouTubeTVSyncClient

	ReplicaClient

	Close() error
}

// NewPostgresClient opens an independent connection for tests and import tools.
func NewPostgresClient(url string) (Client, error) {
	conn, err := db.Open(db.Config{URL: url}, postgres.Driver)
	if err != nil {
		return nil, err
	}
	if err := conn.Pool().Ping(); err != nil {
		conn.Close()
		return nil, err
	}
	return New(conn), nil
}

func New(conn *db.DB) Client {
	return &postgresClient{conn: conn, db: conn.Pool()}
}

type postgresClient struct {
	conn *db.DB
	db   *sql.DB
}

func (c *postgresClient) context(ctx context.Context) context.Context {
	return c.conn.Context(ctx)
}

func (c *postgresClient) Close() error {
	return c.conn.Close()
}

func ensureID(value string) string {
	if value == "" {
		return cuid.New()
	}
	return value
}
