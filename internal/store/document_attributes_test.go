package store_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store"
)

// The column is written and read by both dialects, so this runs under each.
func TestDocumentAttributesRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	u := mustUser(t, s, "+15559156230")

	tests := []struct {
		name       string
		attributes *store.DocumentAttributes
	}{
		{name: "none"},
		{name: "every kind", attributes: &store.DocumentAttributes{
			ImageSize: &store.ImageSizeAttribute{Width: 40, Height: 30},
			Video:     &store.VideoAttribute{RoundMessage: true, SupportsStreaming: true, Nosound: true, Duration: 4.5, Width: 320, Height: 240},
			Audio:     &store.AudioAttribute{Voice: true, Duration: 12, Title: "Twelve", Performer: "The Seconds", Waveform: []byte{0, 1, 255}},
		}},
		{name: "declared but all unknown", attributes: &store.DocumentAttributes{Audio: &store.AudioAttribute{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			created, err := s.AllocateAndCompleteFile(ctx, u.ID, 1, "audio/mpeg", "song.mp3", bigQuota, nil, tt.attributes,
				func(store.File) error { return nil })
			if err != nil {
				t.Fatalf("allocate: %v", err)
			}
			read, err := s.FilesByIDs(ctx, []int64{created.ID})
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			for label, file := range map[string]store.File{"created": created, "read": read[created.ID]} {
				if !reflect.DeepEqual(file.Attributes, tt.attributes) {
					t.Errorf("%s attributes = %+v, want %+v", label, file.Attributes, tt.attributes)
				}
			}
		})
	}
}
