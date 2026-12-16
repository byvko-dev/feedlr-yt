//go:build !dev

package main

import (
	"context"
	"embed"
	"io/fs"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/server/webapi"
	"go.laravel.com/auth"
	"go.laravel.com/web"
)

const development = false

//go:embed assets/*
var files embed.FS

func assets() fs.FS                                        { return files }
func identify(api *webapi.API) web.Middleware              { return auth.Via(api.Identify).Optional() }
func prepareViewer(context.Context, database.Client) error { return nil }
