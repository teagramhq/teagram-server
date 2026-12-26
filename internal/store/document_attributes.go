package store

import (
	"encoding/json"
	"fmt"
)

// DocumentAttributes is what a sender declared about a document, already
// bounded by the caller. These are claims: nothing measures them off the bytes.
// The animated marker is not here because SubtypeRights already carries it.
type DocumentAttributes struct {
	ImageSize *ImageSizeAttribute `json:"image_size,omitempty"`
	Video     *VideoAttribute     `json:"video,omitempty"`
	Audio     *AudioAttribute     `json:"audio,omitempty"`
}

// ImageSizeAttribute is the declared pixel size of an image document.
type ImageSizeAttribute struct {
	Width  int `json:"w"`
	Height int `json:"h"`
}

// VideoAttribute is a declared video. A zero size or duration means unknown.
type VideoAttribute struct {
	RoundMessage      bool    `json:"round,omitempty"`
	SupportsStreaming bool    `json:"streaming,omitempty"`
	Nosound           bool    `json:"nosound,omitempty"`
	Duration          float64 `json:"duration,omitempty"`
	Width             int     `json:"w,omitempty"`
	Height            int     `json:"h,omitempty"`
}

// AudioAttribute is a declared audio track or voice message.
type AudioAttribute struct {
	Voice     bool   `json:"voice,omitempty"`
	Duration  int    `json:"duration,omitempty"`
	Title     string `json:"title,omitempty"`
	Performer string `json:"performer,omitempty"`
	Waveform  []byte `json:"waveform,omitempty"`
}

// encodeDocumentAttributes returns the column value, nil (NULL) for none.
func encodeDocumentAttributes(attributes *DocumentAttributes) ([]byte, error) {
	if attributes == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(attributes)
	if err != nil {
		return nil, fmt.Errorf("encode document attributes: %w", err)
	}
	return encoded, nil
}
