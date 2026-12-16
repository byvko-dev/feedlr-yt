package server

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"

	"go.laravel.com/web"
)

const immutableAsset = "public, max-age=31536000, immutable"

func getAssetsHashes(assets fs.FS) (map[string]string, error) {
	hashes := make(map[string]string)
	err := fs.WalkDir(assets, ".", func(name string, d fs.DirEntry, err error) error {
		if name == "." && errors.Is(err, fs.ErrNotExist) {
			// A Vite development server can run without any built assets.
			return nil
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		file, err := assets.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		hash := sha256.New()
		if _, err := io.Copy(hash, file); err != nil {
			return err
		}
		hashes[name] = fmt.Sprintf("%x", hash.Sum(nil))
		return nil
	})
	return hashes, err
}

func (u *Frontend) staticAsset(r *web.Request) *web.Response {
	name := r.PathValue("name")
	hash, ok := u.hashes[name]
	if !ok {
		return assetError(http.StatusNotFound)
	}
	switch r.PathValue("hash") {
	case "":
		location := url.URL{Path: "/assets/_/" + hash + "/" + name}
		return web.Redirect(location.String()).WithStatus(http.StatusTemporaryRedirect).WithHeader("Cache-Control", "no-store")
	case hash:
		return u.file(name, immutableAsset).WithHeader("Vary", "Accept-Encoding")
	default:
		return assetError(http.StatusNotFound)
	}
}

// Vite paths already contain the hash. Redirecting individual chunks would
// break relative imports of sibling chunks.
func (u *Frontend) asset(r *web.Request) *web.Response {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return assetError(http.StatusMethodNotAllowed).WithHeader("Allow", "GET, HEAD")
	}
	name := r.PathValue("name")
	if !fs.ValidPath(name) || strings.HasPrefix(name, ".") {
		return assetError(http.StatusNotFound)
	}
	policy := "no-cache"
	if strings.HasPrefix(name, "assets/") {
		policy = immutableAsset
	}
	return u.file("ui/"+name, policy)
}

func (u *Frontend) file(name, policy string) *web.Response {
	data, err := fs.ReadFile(u.assets, name)
	if err != nil {
		return assetError(http.StatusNotFound)
	}
	contentType := mime.TypeByExtension(path.Ext(name))
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	res := &web.Response{Status: http.StatusOK, Header: http.Header{}, Body: data}
	return assetHeaders(res.WithHeader("Content-Type", contentType), policy)
}

// A request for a new build can reach a replica running the previous build.
// Never let that temporary miss become a cached CDN error for the new hash.
func assetError(status int) *web.Response {
	return assetHeaders(web.Text(http.StatusText(status)).WithStatus(status), "no-store")
}

func assetHeaders(res *web.Response, policy string) *web.Response {
	return res.WithHeader("Cache-Control", policy).
		WithHeader("CDN-Cache-Control", policy).
		WithHeader("Cloudflare-CDN-Cache-Control", policy).
		WithHeader("X-Content-Type-Options", "nosniff")
}
