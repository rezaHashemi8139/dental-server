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

func (s *AdminService) GetAiDashboard(context.Context, *dentalv1.GetAiDashboardRequest) (*dentalv1.GetAiDashboardResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ListAiUsage(context.Context, *dentalv1.ListAiUsageRequest) (*dentalv1.ListAiUsageResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) GetAiUsageBreakdown(context.Context, *dentalv1.GetAiUsageBreakdownRequest) (*dentalv1.GetAiUsageBreakdownResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) GetAiTurn(context.Context, *dentalv1.GetAiTurnRequest) (*dentalv1.GetAiTurnResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ResolveAiHeldCost(context.Context, *dentalv1.ResolveAiHeldCostRequest) (*dentalv1.ResolveAiHeldCostResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ExportAiUsage(context.Context, *dentalv1.ExportAiUsageRequest) (*dentalv1.ExportAiUsageResponse, error) {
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

func (s *AdminService) GetAiPricing(context.Context, *dentalv1.GetAiPricingRequest) (*dentalv1.GetAiPricingResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) CreateAiPricingPolicy(context.Context, *dentalv1.CreateAiPricingPolicyRequest) (*dentalv1.CreateAiPricingPolicyResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) PreviewAiPricing(context.Context, *dentalv1.PreviewAiPricingRequest) (*dentalv1.PreviewAiPricingResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ListAiOwnerPricing(context.Context, *dentalv1.ListAiOwnerPricingRequest) (*dentalv1.ListAiOwnerPricingResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) SetAiOwnerPricing(context.Context, *dentalv1.SetAiOwnerPricingRequest) (*dentalv1.SetAiOwnerPricingResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) DeleteAiOwnerPricing(context.Context, *dentalv1.DeleteAiOwnerPricingRequest) (*dentalv1.DeleteAiOwnerPricingResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ListAiStatements(context.Context, *dentalv1.ListAiStatementsRequest) (*dentalv1.ListAiStatementsResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) GetAiStatement(context.Context, *dentalv1.GetAiStatementRequest) (*dentalv1.GetAiStatementResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) FinalizeAiStatement(context.Context, *dentalv1.FinalizeAiStatementRequest) (*dentalv1.FinalizeAiStatementResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) MarkAiStatementPaid(context.Context, *dentalv1.MarkAiStatementPaidRequest) (*dentalv1.MarkAiStatementPaidResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) VoidAiStatement(context.Context, *dentalv1.VoidAiStatementRequest) (*dentalv1.VoidAiStatementResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ReplaceAiStatement(context.Context, *dentalv1.ReplaceAiStatementRequest) (*dentalv1.ReplaceAiStatementResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) CreateAiAdjustment(context.Context, *dentalv1.CreateAiAdjustmentRequest) (*dentalv1.CreateAiAdjustmentResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) ListAiAdjustments(context.Context, *dentalv1.ListAiAdjustmentsRequest) (*dentalv1.ListAiAdjustmentsResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) GetAiStatementClinicCopy(context.Context, *dentalv1.GetAiStatementClinicCopyRequest) (*dentalv1.GetAiStatementClinicCopyResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *AdminService) LiftAiPaymentBlock(context.Context, *dentalv1.LiftAiPaymentBlockRequest) (*dentalv1.LiftAiPaymentBlockResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *BillingService) GetMyAiUsage(context.Context, *dentalv1.GetMyAiUsageRequest) (*dentalv1.GetMyAiUsageResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *BillingService) ListMyAiStatements(context.Context, *dentalv1.ListMyAiStatementsRequest) (*dentalv1.ListMyAiStatementsResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}

func (s *BillingService) GetMyAiStatement(context.Context, *dentalv1.GetMyAiStatementRequest) (*dentalv1.GetMyAiStatementResponse, error) {
	return nil, fail(connect.CodeUnimplemented, reasonNotImplemented)
}
