package database

import (
	"database/sql"
	"os"
	"time"

	"github.com/aarondl/sqlboiler/v4/boil"
	"github.com/huandu/go-sqlbuilder"
	_ "github.com/jackc/pgx/v5/stdlib"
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

func init() {
	// Builders hand their SQL to sqlboiler's raw queries, which pass it through as is.
	sqlbuilder.DefaultFlavor = sqlbuilder.PostgreSQL
}

// NewPostgresClient connects to a database migrated with
// internal/database/migrations. Several replicas may share it.
func NewPostgresClient(url string) (Client, error) {
	boil.DebugMode = os.Getenv("DEBUG_SQL") == "true"

	sqldb, err := sql.Open("pgx", url)
	if err != nil {
		return nil, err
	}
	sqldb.SetMaxOpenConns(10)
	sqldb.SetMaxIdleConns(5)
	sqldb.SetConnMaxIdleTime(5 * time.Minute)
	if err := sqldb.Ping(); err != nil {
		sqldb.Close()
		return nil, err
	}

	return &postgresClient{
		db: sqldb,
	}, nil
}

type postgresClient struct {
	db *sql.DB
}

func (c *postgresClient) Close() error {
	return c.db.Close()
}

func toAny[T any](v []T) []any {
	var s []any
	for _, v := range v {
		s = append(s, v)
	}
	return s
}
