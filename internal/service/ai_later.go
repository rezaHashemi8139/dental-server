package service

import (
	"context"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
)

// The AI RPCs that are defined but not built yet. Each method here is replaced when its part
// is built. Written out one by one, so that the compiler still notices a forgotten one.

const reasonNotImplemented = "unimplemented"

func (s *AdminService) GetAiModel(context.Context, *dentalv1.GetAiModelRequest) (*dentalv1.GetAiModelResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) UpdateAiDecisionEngine(context.Context, *dentalv1.UpdateAiDecisionEngineRequest) (*dentalv1.UpdateAiDecisionEngineResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ListAiToolCatalogs(context.Context, *dentalv1.ListAiToolCatalogsRequest) (*dentalv1.ListAiToolCatalogsResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ListAiExchangeRates(context.Context, *dentalv1.ListAiExchangeRatesRequest) (*dentalv1.ListAiExchangeRatesResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) GetAiSpendCheck(context.Context, *dentalv1.GetAiSpendCheckRequest) (*dentalv1.GetAiSpendCheckResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) RunAiSpendCheck(context.Context, *dentalv1.RunAiSpendCheckRequest) (*dentalv1.RunAiSpendCheckResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ListAiSpendChecks(context.Context, *dentalv1.ListAiSpendChecksRequest) (*dentalv1.ListAiSpendChecksResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ListAiAuditRecords(context.Context, *dentalv1.ListAiAuditRecordsRequest) (*dentalv1.ListAiAuditRecordsResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}
