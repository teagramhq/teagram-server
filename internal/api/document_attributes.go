package api

import (
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/store"
)

// Bounds on the values a sender claims for a document. The server does not
// check them against the bytes, so it only keeps them inside these.
const (
	maxDocumentSide    = 10000
	maxDocumentSeconds = 7 * 24 * 60 * 60
	maxWaveformBytes   = 128
)

// documentFileName picks the name of an uploaded document: the one in the file
// name attribute, or the upload's own name when the client sent none. The
// result is still subject to sanitizeFileName.
func documentFileName(attributes []tg.DocumentAttributeClass, uploadName string) string {
	for _, attribute := range attributes {
		if named, ok := attribute.(*tg.DocumentAttributeFilename); ok && named.FileName != "" {
			return named.FileName
		}
	}
	return uploadName
}

// documentAttributes keeps the declared image size, video and audio attributes
// of an upload. A value out of bounds is dropped rather than refused, so the
// send still succeeds. It returns nil when there is nothing to keep.
func documentAttributes(attributes []tg.DocumentAttributeClass) *store.DocumentAttributes {
	var kept store.DocumentAttributes
	for _, attribute := range attributes {
		switch value := attribute.(type) {
		case *tg.DocumentAttributeImageSize:
			// Half a size says nothing, so one bad side drops the attribute.
			if documentSide(value.W) != 0 && documentSide(value.H) != 0 {
				kept.ImageSize = &store.ImageSizeAttribute{Width: value.W, Height: value.H}
			}
		case *tg.DocumentAttributeVideo:
			video := &store.VideoAttribute{
				RoundMessage:      value.RoundMessage,
				SupportsStreaming: value.SupportsStreaming,
				Nosound:           value.Nosound,
				Width:             documentSide(value.W),
				Height:            documentSide(value.H),
			}
			// Written as a positive range so NaN falls outside it.
			if value.Duration >= 0 && value.Duration <= maxDocumentSeconds {
				video.Duration = value.Duration
			}
			kept.Video = video
		case *tg.DocumentAttributeAudio:
			audio := &store.AudioAttribute{
				Voice:     value.Voice,
				Title:     sanitizeFileName(value.Title),
				Performer: sanitizeFileName(value.Performer),
			}
			if value.Duration >= 0 && value.Duration <= maxDocumentSeconds {
				audio.Duration = value.Duration
			}
			if len(value.Waveform) <= maxWaveformBytes {
				audio.Waveform = value.Waveform
			}
			kept.Audio = audio
		}
	}
	if kept == (store.DocumentAttributes{}) {
		return nil
	}
	return &kept
}

// documentSide returns a declared width or height, or 0 (unknown) when it is
// out of bounds.
func documentSide(side int) int {
	if side < 1 || side > maxDocumentSide {
		return 0
	}
	return side
}

// documentAttributesToTL renders the stored claims back onto the wire.
func documentAttributesToTL(kept *store.DocumentAttributes) []tg.DocumentAttributeClass {
	if kept == nil {
		return nil
	}
	var attributes []tg.DocumentAttributeClass
	if size := kept.ImageSize; size != nil {
		attributes = append(attributes, &tg.DocumentAttributeImageSize{W: size.Width, H: size.Height})
	}
	if video := kept.Video; video != nil {
		attributes = append(attributes, &tg.DocumentAttributeVideo{
			RoundMessage:      video.RoundMessage,
			SupportsStreaming: video.SupportsStreaming,
			Nosound:           video.Nosound,
			Duration:          video.Duration,
			W:                 video.Width,
			H:                 video.Height,
		})
	}
	if audio := kept.Audio; audio != nil {
		attributes = append(attributes, &tg.DocumentAttributeAudio{
			Voice:     audio.Voice,
			Duration:  audio.Duration,
			Title:     audio.Title,
			Performer: audio.Performer,
			Waveform:  audio.Waveform,
		})
	}
	return attributes
}
