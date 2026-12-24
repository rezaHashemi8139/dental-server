package provider

import "context"

// Transcriber is a provider that can turn a recording into text.
type Transcriber interface {
	Provider
	// Transcribe makes exactly one paid request and never repeats it. The reply's RequestID and
	// Usage are set whenever the provider gave them, also next to an error.
	Transcribe(ctx context.Context, req TranscriptionRequest) (TranscriptionReply, error)
}

// TranscriptionRequest is one recording for a transcription model.
type TranscriptionRequest struct {
	Model string
	// One of the formats of internal/ai/media.
	MimeType string
	Audio    []byte
	// A new random id for this request alone. It says nothing about the user.
	RequestID string
}

// TranscriptionReply is what was understood; Text may be empty.
type TranscriptionReply struct {
	RequestID string
	Text      string
	Usage     *Usage // nil: not stated
	// The length that the provider counted. nil: not stated.
	AudioMilliseconds *int32
}
