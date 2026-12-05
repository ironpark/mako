package ompview

const (
	MediaImageMaxBytes = 4 << 20
	MediaImageMaxCount = 8
	MediaDraftMaxBytes = 64 << 10
)

type MediaImage struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

type MediaPrompt struct {
	Text   string       `json:"text"`
	Images []MediaImage `json:"images"`
}

type MediaPredictionQuery struct {
	Text   string `json:"text"`
	Cursor int64  `json:"cursor"`
}

type MediaPrediction struct {
	Suffix string `json:"suffix"`
}

type MediaPredictionFeedback struct {
	MediaPredictionQuery
	Suggestion string `json:"suggestion"`
	Accepted   bool   `json:"accepted"`
}

type MediaCapture struct {
	ID string `json:"id"`
}

type MediaMute struct {
	MediaCapture
	Muted bool `json:"muted"`
}

type MediaAudioStatus struct {
	Phase string `json:"phase"`
	Text  string `json:"text,omitempty"`
	Role  string `json:"role,omitempty"`
	Error string `json:"error,omitempty"`
}

// MediaCursor converts an editor UTF-8 byte boundary to the native RPC's
// UTF-16 code-unit offset.
func MediaCursor(text string) int64 {
	var units int64
	for _, r := range text {
		units++
		if r > 0xffff {
			units++
		}
	}
	return units
}

// ValidMediaCursor excludes positions between a surrogate pair.
func ValidMediaCursor(text string, cursor int64) bool {
	if cursor < 0 {
		return false
	}
	for _, r := range text {
		if cursor <= 0 {
			return cursor == 0
		}
		cursor--
		if r > 0xffff {
			cursor--
		}
	}
	return cursor == 0
}
