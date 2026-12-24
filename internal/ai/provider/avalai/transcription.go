package avalai

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"

	"dental-server/internal/ai/provider"
)

var _ provider.Transcriber = (*Client)(nil)

// fileNames are fixed: a user's own file name could be a patient's.
var fileNames = map[string]string{"audio/webm": "audio.webm", "audio/mpeg": "audio.mp3", "audio/wav": "audio.wav"}

// languageFields name the field for the spoken language. A model that is not here is sent none,
// because a field that it does not know can make AvalAI refuse the recording. gpt-transcribe takes
// a list, "languages"; how a form writes that list is not known yet.
var languageFields = map[string]string{"whisper-1": "language", "gpt-4o-transcribe": "language", "gpt-4o-mini-transcribe": "language"}

// transcriptionAnswer is what is read of the answer; the rest is ignored.
type transcriptionAnswer struct {
	Text  *string `json:"text"`
	Usage *struct {
		InputTokens  int32    `json:"input_tokens"`
		OutputTokens int32    `json:"output_tokens"`
		TotalTokens  int32    `json:"total_tokens"`
		Seconds      *float64 `json:"seconds"`
	} `json:"usage"`
}

// Transcribe sends POST /v1/audio/transcriptions.
func (c *Client) Transcribe(ctx context.Context, req provider.TranscriptionRequest) (provider.TranscriptionReply, error) {
	body, contentType, ok := transcriptionBody(req)
	if !ok {
		return provider.TranscriptionReply{}, &provider.Error{Category: provider.BadRequest, Stage: "encode"}
	}
	res, err := c.do(ctx, "POST", "/v1/audio/transcriptions", nil, contentType, body)
	reply := provider.TranscriptionReply{}
	if err == nil {
		reply, ok = parseTranscription(res.body)
	}
	if res != nil {
		reply.RequestID = requestIDOf(res.header)
	}
	if err == nil && !ok {
		err = &provider.Error{Category: provider.InvalidResponse, Status: 200}
	}
	return reply, err
}

func transcriptionBody(req provider.TranscriptionRequest) (body []byte, contentType string, ok bool) {
	name, ok := fileNames[req.MimeType]
	if !ok {
		return nil, "", false
	}
	var b bytes.Buffer
	b.Grow(len(req.Audio) + 1024)
	form := multipart.NewWriter(&b)
	file, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="` + name + `"`}, "Content-Type": {req.MimeType}})
	if err == nil {
		_, err = file.Write(req.Audio)
	}
	// Only documented fields. A safety_identifier, as chats have it, is not one here, so a
	// transcription whose reply is lost cannot be found among AvalAI's transactions.
	if err == nil {
		err = form.WriteField("model", req.Model)
	}
	if field := languageFields[req.Model]; err == nil && field != "" && req.Language != "" {
		err = form.WriteField(field, req.Language)
	}
	if err == nil {
		err = form.Close()
	}
	return b.Bytes(), form.FormDataContentType(), err == nil
}

// parseTranscription reads an answer. ok is false when it has no text at all; an empty text is
// an answer: nothing was understood.
func parseTranscription(body []byte) (reply provider.TranscriptionReply, ok bool) {
	var in transcriptionAnswer
	if err := json.Unmarshal(body, &in); err != nil {
		return reply, false
	}
	if u := in.Usage; u != nil {
		if u.InputTokens > 0 && u.OutputTokens >= 0 && u.TotalTokens >= 0 {
			reply.Usage = &provider.Usage{Input: u.InputTokens, Output: u.OutputTokens, Total: u.TotalTokens}
		}
		if u.Seconds != nil && *u.Seconds >= 0 && *u.Seconds < math.MaxInt32/1000 {
			length := int32(math.Ceil(*u.Seconds * 1000))
			reply.AudioMilliseconds = &length
		}
	}
	if in.Text == nil {
		return reply, false
	}
	reply.Text = *in.Text
	return reply, true
}

// requestIDOf is AvalAI's id of a request, which finds its exact cost: also an answer that
// failed can have been paid.
func requestIDOf(header http.Header) string {
	if id := header.Get("avalai-request-id"); requestIDPattern.MatchString(id) {
		return id
	}
	return ""
}
