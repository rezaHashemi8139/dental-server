package service

import (
	"context"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
)

// The AI RPCs that are defined but not built yet. Each method here is replaced when its part
// is built. Written out one by one, so that the compiler still notices a forgotten one.

const reasonNotImplemented = "unimplemented"

func (s *AdminService) UpdateAiDecisionEngine(context.Context, *dentalv1.UpdateAiDecisionEngineRequest) (*dentalv1.UpdateAiDecisionEngineResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ListAiToolCatalogs(context.Context, *dentalv1.ListAiToolCatalogsRequest) (*dentalv1.ListAiToolCatalogsResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}
