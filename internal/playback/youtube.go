package playback

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	youtubeCore "github.com/cufee/feedlr-yt/internal/api/youtube/core"
)

// Media requests use the same client identity as the core's anonymous player response.
const visionOSAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 15_7_3) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15"

type range_ struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type youtubeFormat struct {
	Itag           int     `json:"itag"`
	URL            string  `json:"url"`
	MimeType       string  `json:"mimeType"`
	Bitrate        int64   `json:"bitrate"`
	AverageBitrate int64   `json:"averageBitrate"`
	Width          int     `json:"width"`
	Height         int     `json:"height"`
	FPS            float64 `json:"fps"`
	InitRange      *range_ `json:"initRange"`
	IndexRange     *range_ `json:"indexRange"`
	ApproxDuration string  `json:"approxDurationMs"`
	SampleRate     string  `json:"audioSampleRate"`
	Channels       int     `json:"audioChannels"`
	IsDRC          bool    `json:"isDrc"`
	ColorInfo      *struct {
		Transfer string `json:"transferCharacteristics"`
	} `json:"colorInfo"`
	AudioTrack *struct {
		DisplayName string `json:"displayName"`
		ID          string `json:"id"`
		IsDefault   bool   `json:"audioIsDefault"`
	} `json:"audioTrack"`
	DRMFamilies []string `json:"drmFamilies"`
}

type playerResponse struct {
	PlayabilityStatus struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"playabilityStatus"`
	VideoDetails struct {
		LengthSeconds string `json:"lengthSeconds"`
		IsLive        bool   `json:"isLive"`
		IsUpcoming    bool   `json:"isUpcoming"`
	} `json:"videoDetails"`
	StreamingData struct {
		AdaptiveFormats []youtubeFormat `json:"adaptiveFormats"`
	} `json:"streamingData"`
}

func (s *Service) player(ctx context.Context, id string) (*playerResponse, error) {
	data, err := youtubeCore.Player(ctx, id, s.coreBaseURL)
	if err != nil {
		var coreError *youtubeCore.Error
		if errors.As(err, &coreError) && coreError.Code == "invalid_response" {
			return nil, errors.Join(ErrInvalidManifest, err)
		}
		return nil, err
	}
	var p playerResponse
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, errors.Join(ErrInvalidManifest, err)
	}
	return &p, nil
}

// extract asks YouTube for a video's streams and builds its DASH manifest.
func (s *Service) extract(ctx context.Context, id string) (*resolved, error) {
	p, err := s.player(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.PlayabilityStatus.Status != "OK" {
		return nil, fmt.Errorf("YouTube: %s: %s", p.PlayabilityStatus.Status, p.PlayabilityStatus.Reason)
	}
	if p.VideoDetails.IsLive || p.VideoDetails.IsUpcoming {
		return nil, errors.New("live or upcoming video")
	}
	m, err := buildManifest(p.StreamingData.AdaptiveFormats)
	if err != nil {
		return nil, errors.Join(ErrInvalidManifest, err)
	}
	m.Periods[0] = m.Periods[0].withoutStableVolumeDuplicates()
	r, err := s.collect(m)
	if err != nil && !errors.Is(err, ErrExpired) {
		return nil, errors.Join(ErrInvalidManifest, err)
	}
	return r, err
}

const roleScheme = "urn:mpeg:dash:role:2011"

// buildManifest groups YouTube's adaptive formats into adaptation sets by
// container, codec family (so one set holds a whole AVC or VP9 ladder),
// audio recording and stable volume. Representation IDs follow
// itag[-trackID][-drc], the scheme withoutStableVolumeDuplicates reads.
func buildManifest(formats []youtubeFormat) (mpd, error) {
	type setKey struct {
		mime, codec, track string
		drc                bool
	}
	type track struct {
		language, label string
		original        bool
	}
	var sets []adaptation
	var keys []setKey
	index := map[setKey]int{}
	tracks := map[string]track{}
	ids := map[string]bool{}
	var duration float64
	for _, f := range formats {
		mime, params, _ := strings.Cut(f.MimeType, ";")
		_, codecs, _ := strings.Cut(params, `codecs="`)
		codec, _, _ := strings.Cut(strings.TrimSuffix(codecs, `"`), ",")
		kind, _, _ := strings.Cut(mime, "/")
		if (kind != "audio" && kind != "video") || codec == "" || f.URL == "" || len(f.DRMFamilies) > 0 || f.InitRange == nil || f.IndexRange == nil || f.Bitrate <= 0 {
			continue
		}
		if f.ColorInfo != nil && f.ColorInfo.Transfer != "" && f.ColorInfo.Transfer != "COLOR_TRANSFER_CHARACTERISTICS_BT709" {
			continue // HDR on an SDR display looks washed out.
		}
		family, _, _ := strings.Cut(codec, ".")
		key := setKey{mime: mime, codec: family, drc: f.IsDRC}
		rep := representation{
			ID: strconv.Itoa(f.Itag), Bandwidth: cmp.Or(f.AverageBitrate, f.Bitrate), Codecs: codec, BaseURL: f.URL,
			Segment: &segmentBase{IndexRange: f.IndexRange.Start + "-" + f.IndexRange.End, Initialization: initialization{Range: f.InitRange.Start + "-" + f.InitRange.End}},
		}
		if kind == "video" {
			rep.Width, rep.Height = f.Width, f.Height
			if f.FPS > 0 {
				rep.FrameRate = strconv.Itoa(int(f.FPS + 0.5))
			}
		} else {
			rep.Sampling = f.SampleRate
			if f.Channels > 0 {
				rep.Channels = &role{Scheme: "urn:mpeg:dash:23003:3:audio_channel_configuration:2011", Value: strconv.Itoa(f.Channels)}
			}
			if t := f.AudioTrack; t != nil && t.ID != "" {
				// IDs such as "en-US.4": a language, then the kind of recording.
				key.track = t.ID
				rep.ID += "-" + t.ID
				language, _, _ := strings.Cut(t.ID, ".")
				tracks[t.ID] = track{language: language, label: t.DisplayName, original: t.IsDefault || strings.Contains(strings.ToLower(t.DisplayName), "original")}
			}
		}
		if f.IsDRC {
			rep.ID += "-drc"
		}
		if ids[rep.ID] {
			continue
		}
		ids[rep.ID] = true
		if ms, err := strconv.ParseFloat(f.ApproxDuration, 64); err == nil && ms/1000 > duration {
			duration = ms / 1000
		}
		i, ok := index[key]
		if !ok {
			i = len(sets)
			index[key] = i
			keys = append(keys, key)
			sets = append(sets, adaptation{ID: strconv.Itoa(i), MIME: mime, ContentType: kind})
		}
		sets[i].Representations = append(sets[i].Representations, rep)
	}
	if duration <= 0 {
		return mpd{}, errors.New("no DASH formats")
	}
	for i, key := range keys {
		// Single-recording manifests omit language roles, as the player expects.
		if t, ok := tracks[key.track]; ok && len(tracks) > 1 {
			sets[i].Lang, sets[i].Label = t.language, t.label
			switch {
			case strings.Contains(strings.ToLower(t.label), "descriptive"):
				sets[i].Roles = []role{{roleScheme, "alternate"}, {roleScheme, "description"}}
			case t.original:
				sets[i].Roles = []role{{roleScheme, "main"}}
			default:
				sets[i].Roles = []role{{roleScheme, "alternate"}, {roleScheme, "dub"}}
			}
		}
		if key.drc {
			sets[i].Roles = append(sets[i].Roles, role{roleScheme, "enhanced-audio-intelligibility"})
			if sets[i].Label != "" {
				sets[i].Label += " (Stable Volume)"
			}
		}
		slices.SortStableFunc(sets[i].Representations, func(a, b representation) int { return cmp.Compare(a.Bandwidth, b.Bandwidth) })
	}
	return mpd{
		XMLNS: "urn:mpeg:dash:schema:mpd:2011", Type: "static", Profiles: "urn:mpeg:dash:profile:isoff-on-demand:2011",
		Duration: "PT" + strconv.FormatFloat(duration, 'f', 3, 64) + "S", MinBuffer: "PT1.5S",
		Periods: []period{{Sets: sets}},
	}, nil
}

// mediaURL accepts only signed googlevideo.com URLs and returns their expiry.
func mediaURL(raw string) (*url.URL, time.Time, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.Port() != "" || !googleVideoHost.MatchString(u.Hostname()) || u.Path != "/videoplayback" {
		return nil, time.Time{}, errors.New("media origin not allowed")
	}
	exp, err := strconv.ParseInt(u.Query().Get("expire"), 10, 64)
	if err != nil {
		return nil, time.Time{}, errors.New("missing URL expiry")
	}
	return u, time.Unix(exp, 0).Add(-5 * time.Second), nil
}
