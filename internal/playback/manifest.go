package playback

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const HLSContentType = "application/vnd.apple.mpegurl"

type resolved struct {
	Master     []byte
	Targets    map[string]string
	Headers    map[string]string
	Audio      []rendition
	Video      string
	Qualities  []Quality
	IsLive     bool
	ExpiresAt  time.Time
	cacheUntil time.Time
}

// Only the master allowlist and a fresh session key go into Postgres. A child
// can contain thousands of URLs, or change on each live reload. Its encrypted
// references work on any replica without persisting or re-fetching the list.
type resources struct {
	Targets map[string]string
	Headers map[string]string
	Key     []byte
}

type AudioTrack struct {
	Language string `json:"lang"`
	Name     string `json:"name"`
}

type rendition struct {
	AudioTrack
	url                 string
	original, preferred bool
}

// YouTube repeats recordings across bitrate groups. The original can be
// last and marked DEFAULT=NO even when every other recording is a dub.
func (r *resolved) selectAudio(want AudioTrack) rendition {
	best, selected := -1, rendition{}
	for _, a := range r.Audio {
		score := 0
		if a.preferred {
			score = 1
		}
		if a.original {
			score = 2
		}
		if want != (AudioTrack{}) && (want.Language == "" || want.Language == a.Language) && (want.Name == "" || want.Name == a.Name) {
			score += 3
		}
		if score >= best {
			best, selected = score, a
		}
	}
	return selected
}

func (r *resolved) manifest(audio *AudioTrack, result *Result) ([]byte, resources, error) {
	res := resources{Targets: r.Targets, Headers: r.Headers, Key: make([]byte, 32)}
	rand.Read(res.Key)
	if audio == nil {
		return r.Master, res, nil
	}
	selected := r.selectAudio(*audio)
	if selected.url == "" {
		return nil, resources{}, ErrInvalidManifest
	}
	result.SelectedAudio = &selected.AudioTrack
	for _, a := range r.Audio {
		if !slices.Contains(result.AudioTracks, a.AudioTrack) {
			result.AudioTracks = append(result.AudioTracks, a.AudioTrack)
		}
	}
	res.Targets = map[string]string{"0.m3u8": selected.url}
	return []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=160000\nmedia/0.m3u8\n"), res, nil
}

var resolution = regexp.MustCompile(`[:,]RESOLUTION=([0-9]+)x([0-9]+)(?:,|$)`)
var mediaAttribute = regexp.MustCompile(`[:,]([A-Z0-9-]+)=("[^"]*"|[^,"]+)`)

func (r *resolved) parseMaster(base *url.URL, body io.Reader) error {
	r.Targets = make(map[string]string)
	var master bytes.Buffer
	err := rewrite(&master, body, 1<<20, func(tag, raw string, playlist bool, _ uint64) (string, error) {
		u, expiry, err := mediaURL(base, raw)
		if err != nil || len(r.Targets) >= 512 {
			return "", ErrInvalidManifest
		}
		if !expiry.IsZero() && expiry.Before(r.ExpiresAt) {
			r.ExpiresAt = expiry
		}
		target := u.String()
		if strings.HasPrefix(tag, "#EXT-X-MEDIA:") {
			attrs := map[string]string{}
			for _, m := range mediaAttribute.FindAllStringSubmatch(tag, -1) {
				attrs[m[1]] = strings.Trim(m[2], `"`)
			}
			if attrs["TYPE"] == "AUDIO" {
				r.Audio = append(r.Audio, rendition{
					AudioTrack: AudioTrack{Language: attrs["LANGUAGE"], Name: attrs["NAME"]}, url: target,
					original:  strings.Contains(strings.ToLower(attrs["NAME"]), "original") || strings.HasSuffix(attrs["YT-EXT-AUDIO-CONTENT-ID"], ".4"),
					preferred: attrs["DEFAULT"] == "YES",
				})
			}
		}
		if strings.HasPrefix(tag, "#EXT-X-STREAM-INF:") {
			if r.Video == "" {
				r.Video = target
			}
			if match := resolution.FindStringSubmatch(tag); match != nil {
				w, _ := strconv.Atoi(match[1])
				h, _ := strconv.Atoi(match[2])
				q := Quality{w, h}
				if w > 0 && h > 0 && !slices.Contains(r.Qualities, q) {
					r.Qualities = append(r.Qualities, q)
				}
			}
		}
		local := strconv.Itoa(len(r.Targets))
		if playlist {
			local += ".m3u8"
		}
		r.Targets[local] = target
		return "media/" + local, nil
	})
	if err != nil || r.Video == "" {
		return ErrInvalidManifest
	}
	r.Master = master.Bytes()
	slices.SortFunc(r.Qualities, func(a, b Quality) int { return cmp.Or(cmp.Compare(b.Height, a.Height), cmp.Compare(b.Width, a.Width)) })
	return nil
}

// Preserve timing, byte ranges, codec metadata and rendition groups. URI
// attributes are quoted strings, not comma-separated fields (e.g. CODECS).
var uriAttribute = regexp.MustCompile(`[:,]URI="([^"\r\n]+)"`)

func rewrite(dst io.Writer, body io.Reader, limit int64, replace func(tag, raw string, playlist bool, sequence uint64) (string, error)) error {
	input := &io.LimitedReader{R: body, N: limit + 1}
	scan := bufio.NewScanner(input)
	if !scan.Scan() || scan.Text() != "#EXTM3U" {
		return ErrInvalidManifest
	}
	out := bufio.NewWriterSize(dst, 64<<10)
	out.WriteString("#EXTM3U\n")
	var sequence uint64
	var written int64 = 8
	var variant string
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			local, err := replace(variant, line, variant != "", sequence)
			if err != nil {
				return err
			}
			sequence++
			variant = ""
			line = local
		} else if !strings.HasPrefix(line, "#EXT") {
			continue
		} else {
			tag, value, _ := strings.Cut(line, ":")
			switch tag {
			case "#EXT-X-STREAM-INF":
				variant = line
			case "#EXT-X-MEDIA-SEQUENCE":
				first, err := strconv.ParseUint(value, 10, 64)
				if err != nil {
					return ErrInvalidManifest
				}
				sequence = first
			case "#EXT-X-SERVER-CONTROL", "#EXT-X-PART-INF", "#EXT-X-PART", "#EXT-X-PRELOAD-HINT", "#EXT-X-RENDITION-REPORT":
				// We always request a full, non-blocking playlist. Advertise only complete segments.
				continue
			case "#EXT-X-SKIP", "#EXT-X-DEFINE", "#EXT-X-CONTENT-STEERING":
				return ErrInvalidManifest
			}
			if strings.Contains(line, "URI=") {
				match := uriAttribute.FindStringSubmatchIndex(line)
				if match == nil || strings.Count(line, "URI=") != 1 {
					return ErrInvalidManifest
				}
				playlist := tag == "#EXT-X-MEDIA" || tag == "#EXT-X-I-FRAME-STREAM-INF" || tag == "#EXT-X-IMAGE-STREAM-INF"
				local, err := replace(line, line[match[2]:match[3]], playlist, sequence)
				if err != nil {
					return err
				}
				line = line[:match[2]] + local + line[match[3]:]
			}
			if strings.Contains(line, "//") || strings.ContainsAny(line, "\r\x00") {
				return ErrInvalidManifest
			}
		}
		written += int64(len(line) + 1)
		if written > 2*limit {
			return ErrInvalidManifest
		}
		if _, err := out.WriteString(line); err != nil {
			return err
		}
		if err := out.WriteByte('\n'); err != nil {
			return err
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if input.N <= 0 || variant != "" {
		return ErrInvalidManifest
	}
	return out.Flush()
}

func (s *Service) openResource(ctx context.Context, res resources, id, method, byteRange string) (*http.Response, error) {
	block, err := aes.NewCipher(res.Key)
	if err != nil {
		return nil, ErrNotFound
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	path, encrypted, sealed := strings.Cut(id, "?t=")
	playlist := strings.HasSuffix(path, ".m3u8")
	target := res.Targets[id]
	if sealed {
		data, err := base64.RawURLEncoding.Strict().DecodeString(encrypted)
		if err != nil {
			return nil, ErrNotFound
		}
		plain, err := aead.Open(nil, nil, data, []byte(path))
		if err != nil {
			return nil, ErrNotFound
		}
		target = string(plain)
	}
	if target == "" {
		return nil, ErrNotFound
	}
	if !playlist {
		resp, err := s.request(ctx, method, target, byteRange, res.Headers)
		if err != nil {
			return nil, err
		}
		// Never expose raw signed URLs or active documents as a binary resource.
		mime := strings.ToLower(resp.Header.Get("Content-Type"))
		if resp.StatusCode < 300 && (strings.Contains(mime, "mpegurl") || strings.Contains(mime, "html")) {
			resp.Body.Close()
			return nil, ErrInvalidManifest
		}
		return resp, nil
	}
	if byteRange != "" {
		return nil, ErrInvalidRange
	}
	// Always GET even for HEAD: the rewritten content length differs. Never
	// serve a cached live playlist, nor forward upstream validators for it.
	resp, err := s.request(ctx, http.MethodGet, target, "", res.Headers)
	if err != nil || resp.StatusCode >= 300 {
		return resp, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ErrInvalidManifest
	}
	// Validate the whole playlist before committing a response. Unlink now so
	// errors, disconnects and process exit all reclaim the spool on close.
	body, err := os.CreateTemp("", "feedlr-hls-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(body.Name()); err != nil {
		body.Close()
		return nil, err
	}
	defer func() {
		if body != nil {
			body.Close()
		}
	}()
	base, _ := url.Parse(target)
	err = rewrite(body, resp.Body, 32<<20, func(tag, raw string, child bool, sequence uint64) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		u, _, err := mediaURL(base, raw)
		if err != nil {
			return "", err
		}
		// hls.js compares overlapping fragment paths without their queries. Bind
		// a fresh randomized ciphertext to that path even if the CDN URL rotates.
		local := "s" + strconv.FormatUint(sequence, 10)
		if tag != "" {
			local += "-ref"
		}
		if child {
			local += ".m3u8"
		}
		data := aead.Seal(nil, nil, []byte(u.String()), []byte(local))
		local += "?t=" + base64.RawURLEncoding.EncodeToString(data)
		// Leave at least half of Fiber's 8 KiB read buffer for request headers.
		if len(local) > 4000 {
			return "", ErrInvalidManifest
		}
		return local, nil
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	size, err := body.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	response := &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": {HLSContentType}, "Content-Length": {strconv.FormatInt(size, 10)}},
		ContentLength: size, Body: body,
	}
	body = nil // ownership transferred to OpenMedia
	return response, nil
}
