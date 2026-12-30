package service

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/releases"
)

// The speech model on offer to the desktop apps (internal/releases/speech.go).

func (s *AdminService) speechModel() *dentalv1.SpeechModel {
	model := s.d.Releases.SpeechModel()
	if model == nil {
		return nil
	}
	return &dentalv1.SpeechModel{Version: model.Version, Size: model.Size()}
}

func (s *AdminService) GetSpeechModel(context.Context, *dentalv1.GetSpeechModelRequest) (*dentalv1.GetSpeechModelResponse, error) {
	return &dentalv1.GetSpeechModelResponse{Model: s.speechModel()}, nil
}

func (s *AdminService) UploadSpeechModelPart(_ context.Context, req *dentalv1.UploadSpeechModelPartRequest) (*dentalv1.UploadSpeechModelPartResponse, error) {
	if err := s.d.Releases.AddSpeechPart(req.GetOffset(), req.GetData()); err != nil {
		return nil, speechModelError(err)
	}
	return &dentalv1.UploadSpeechModelPartResponse{}, nil
}

func (s *AdminService) PublishSpeechModel(ctx context.Context, req *dentalv1.PublishSpeechModelRequest) (*dentalv1.PublishSpeechModelResponse, error) {
	version, err := releases.ParseVersion(req.GetVersion())
	if err != nil {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	if err := s.d.Releases.PublishSpeech(version); err != nil {
		slog.Warn("speech model not published", "version", version, "error", err)
		return nil, speechModelError(err)
	}
	slog.Info("speech model published", "version", version, "admin", adminSessionFrom(ctx).AdminID.String())
	return &dentalv1.PublishSpeechModelResponse{Model: s.speechModel()}, nil
}

func speechModelError(err error) error {
	switch {
	case errors.Is(err, releases.ErrUploadPart):
		return fail(connect.CodeAborted, reasonSpeechModelUploadBroken)
	case errors.Is(err, releases.ErrSpeechArchive):
		return fail(connect.CodeInvalidArgument, reasonSpeechModelInvalid)
	case errors.Is(err, releases.ErrSpeechVersion):
		return fail(connect.CodeFailedPrecondition, reasonSpeechModelNotNewer)
	}
	return internal(err)
}
