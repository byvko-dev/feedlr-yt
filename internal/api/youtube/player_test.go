package youtube

import "testing"

func TestVideoTypeDetection(t *testing.T) {
	client := liveClient(t)
	for _, v := range []struct {
		id           string
		description  string
		expectedType VideoType
	}{
		{"GODPh96F0M0", "past stream (VOD)", VideoTypeStreamRecording},
		{"aARsNGL-Xwc", "regular video", VideoTypeVideo},
		{"KeLmi62DmjU", "short", VideoTypeShort},
		{"H4iECWYllc4", "short with landscape thumbnail", VideoTypeShort},
		{"1GA8AngP758", "recent regression", VideoTypeShort},
	} {
		t.Run(v.description, func(t *testing.T) {
			details, err := client.GetVideoPlayerDetailsContext(t.Context(), v.id)
			if err != nil {
				t.Fatal(err)
			}
			if details.Type != v.expectedType {
				t.Errorf("type mismatch: got %s, want %s", details.Type, v.expectedType)
			}
		})
	}
}
