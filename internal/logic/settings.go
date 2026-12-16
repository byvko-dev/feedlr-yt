package logic

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/cufee/feedlr-yt/internal/api/sponsorblock"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/types"
)

func defaultSettings() types.SettingsPageProps {
	return types.SettingsPageProps{
		PlayerVolume: 100,
		SponsorBlock: types.SponsorBlockSettingsProps{
			SponsorBlockEnabled:             true,
			AvailableSponsorBlockCategories: slices.Clone(sponsorblock.AvailableCategories),
			SelectedSponsorBlockCategories:  []string{sponsorblock.SelfPromo.Value, sponsorblock.Sponsor.Value, sponsorblock.Interaction.Value},
		},
		PodcastSegments: types.PodcastSegmentSettingsProps{
			Enabled:             true,
			AvailableCategories: slices.Clone(sponsorblock.PodcastAvailableCategories),
			SelectedCategories: []string{
				sponsorblock.Sponsor.Value, sponsorblock.SelfPromo.Value, sponsorblock.Interaction.Value,
				sponsorblock.Preview.Value, sponsorblock.PodcastHook.Value, sponsorblock.PodcastTangents.Value,
			},
		},
	}
}

func (l *Library) TogglePodcastSegments(ctx context.Context, userID string) (types.SettingsPageProps, error) {
	if _, err := GetUserSettings(ctx, l.DB, userID); err != nil {
		return types.SettingsPageProps{}, err
	}
	if err := l.DB.PatchUserSettings(ctx, userID, database.SettingsPatch{TogglePodcastEnabled: true}); err != nil {
		return types.SettingsPageProps{}, err
	}
	return GetUserSettings(ctx, l.DB, userID)
}

func GetUserSettings(ctx context.Context, db database.SettingsClient, id string) (types.SettingsPageProps, error) {
	settings, err := db.GetUserSettings(ctx, id)
	if err != nil && !database.IsErrNotFound(err) {
		return types.SettingsPageProps{}, err
	}
	if settings == nil || database.IsErrNotFound(err) {
		defaults := defaultSettings()
		data, err := defaults.Encode()
		if err != nil {
			return types.SettingsPageProps{}, err
		}
		if atomic, ok := db.(interface {
			GetOrCreateUserSettings(context.Context, string, []byte) (*models.Setting, error)
		}); ok {
			settings, err = atomic.GetOrCreateUserSettings(ctx, id, data)
		} else {
			settings = &models.Setting{UserID: id, Data: data}
			err = db.UpsertSettings(ctx, settings)
		}
		if err != nil {
			return types.SettingsPageProps{}, err
		}
	}

	var props types.SettingsPageProps
	if err := props.Decode(settings); err != nil {
		return types.SettingsPageProps{}, err
	}

	// Hydrate legacy records only in memory: writing back the whole record
	// could overwrite concurrent preference edits. Preserve explicit opt-outs.
	if props.PodcastSegments.AvailableCategories == nil {
		var presence struct{ PodcastSegments struct{ Enabled *bool } }
		if err := json.Unmarshal(settings.Data, &presence); err != nil {
			return types.SettingsPageProps{}, err
		}
		defaults := defaultSettings().PodcastSegments
		props.PodcastSegments.AvailableCategories = defaults.AvailableCategories
		if presence.PodcastSegments.Enabled == nil {
			props.PodcastSegments.Enabled = defaults.Enabled
		}
		if props.PodcastSegments.SelectedCategories == nil {
			props.PodcastSegments.SelectedCategories = defaults.SelectedCategories
		}
	}
	return props, nil
}
