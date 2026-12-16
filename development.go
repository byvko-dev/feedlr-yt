//go:build dev

package main

import (
	"context"
	"io/fs"
	"os"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/server/webapi"
	"github.com/cufee/feedlr-yt/internal/sessions"
	"go.laravel.com/auth"
	"go.laravel.com/web"
)

const development = true
const mockUser = "dev-mock-user"

func assets() fs.FS { return os.DirFS(".") }
func identify(*webapi.API) web.Middleware {
	return auth.Via(func(*web.Request) (*sessions.Viewer, error) {
		return &sessions.Viewer{ID: mockUser}, nil
	}).Optional()
}
func prepareViewer(ctx context.Context, store database.Client) error {
	_, err := store.GetUser(ctx, mockUser)
	if database.IsErrNotFound(err) {
		_, err = store.CreateUser(ctx, mockUser, "dev-user")
	}
	return err
}
