package youtube

import (
	"testing"
	"time"
)

func TestGetPlaylistVideosContext(t *testing.T) {
	client := liveClient(t)
	for _, id := range []string{"UCUyeluBRhGPCW4rPe_UvBZQ", "UCXuqSBlHAE6Xw-yeJA0Tunw"} {
		t.Run(id, func(t *testing.T) {
			playlist, err := ChannelUploadsPlaylistID(id)
			if err != nil {
				t.Fatal(err)
			}
			videos, err := client.GetPlaylistVideosContext(t.Context(), playlist, time.Time{}, 3)
			if err != nil {
				t.Fatal(err)
			}
			if len(videos) != 3 {
				t.Errorf("expected 3 videos, got %v", len(videos))
			}
		})
	}
}
