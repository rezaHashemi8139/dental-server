package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/hex"
	"math/big"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	dentalv1 "dental-server/gen/dental/v1"
)

const reasonAiExportTooLarge = "ai_export_too_large"

// maxAiExportRows is AC-89.
const maxAiExportRows = 100_000

// csvText makes a text cell harmless: a spreadsheet would run one that starts like a formula.
// Where the list separator is a semicolon, one in the text would start another cell. For texts
// only; a number of ours may start with a minus sign.
func csvText(text string) string {
	text = csvSeparators.Replace(text)
	if start := strings.TrimLeft(text, " "); start != "" && strings.ContainsRune("=+-@", rune(start[0])) {
		return "'" + text
	}
	return text
}

var csvSeparators = strings.NewReplacer(";", " ", "\t", " ", "\r", " ", "\n", " ")

// csvBOM tells spreadsheets that the file is UTF-8.
const csvBOM = "\ufeff"

var aiUsageCSVHeader = []string{"created_at_tehran", "usage_id", "turn_id", "owner", "clinic", "user", "provider", "model", "task", "operation",
	"attempt", "succeeded", "error", "provider_request_id", "input_tokens", "cached_input_tokens", "output_tokens", "reasoning_tokens", "total_tokens",
	"audio_seconds", "images", "cost_status", "estimated_cost_usd", "exact_cost_usd", "rials_per_usd", "rate_source", "provider_cost_rials", "charge_rials",
	"margin_rials", "pricing_version"}

func aiUsageCSVRow(r *dentalv1.AiUsageRecord) []string {
	number := func(n uint64) string { return strconv.FormatUint(n, 10) }
	name := func(value, prefix string) string { return strings.ToLower(strings.TrimPrefix(value, prefix)) }
	t := r.GetTokens()
	return []string{
		r.GetCreatedAt().AsTime().In(tehran).Format(time.DateTime), hex.EncodeToString(r.GetId()), hex.EncodeToString(r.GetTurnId()),
		csvText(r.GetOwnerName()), csvText(r.GetClinicName()), csvText(r.GetUserName()), csvText(r.GetProviderId()), csvText(r.GetModelId()),
		name(r.GetTask().String(), "AI_TASK_TYPE_"), name(r.GetOperation().String(), "AI_OPERATION_"),
		number(uint64(r.GetAttempt())), strconv.FormatBool(r.GetSucceeded()), r.GetErrorCategory(), csvText(r.GetProviderRequestId()),
		number(t.GetInput()), number(t.GetCachedInput()), number(t.GetOutput()), number(t.GetReasoning()), number(t.GetTotal()),
		number(uint64(r.GetAudioSeconds())), number(uint64(r.GetImages())),
		name(r.GetCostStatus().String(), "AI_COST_STATUS_"), r.GetEstimatedCostDec(), r.GetExactCostDec(),
		r.GetExchangeRateDec(), name(r.GetExchangeRateSource().String(), "AI_RATE_SOURCE_"), r.GetProviderCostRialsDec(), r.GetChargeRialsDec(),
		decimalText(new(big.Rat).Sub(rat(r.GetChargeRialsDec()), rat(r.GetProviderCostRialsDec())), 6), number(uint64(r.GetPricingVersion())),
	}
}

// ExportAiUsage writes the filtered calls as CSV, the newest first. It holds costs and margins,
// so its name says that it is internal; what a clinic may have is GetAiStatementClinicCopy.
func (s *AdminService) ExportAiUsage(ctx context.Context, req *dentalv1.ExportAiUsageRequest) (*dentalv1.ExportAiUsageResponse, error) {
	filter, ok := aiUsageFilterFrom(req.GetFilter())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	var file bytes.Buffer
	file.WriteString(csvBOM)
	out := csv.NewWriter(&file)
	if err := out.Write(aiUsageCSVHeader); err != nil {
		return nil, internal(err)
	}
	// One row more than allowed shows that there are too many.
	rows, err := s.d.DB.Query(ctx, `SELECT `+aiRecordFields+aiUsageFrom+filter.where+` ORDER BY c.created_at DESC, c.id DESC LIMIT `+strconv.Itoa(maxAiExportRows+1), filter.args...)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if n++; n > maxAiExportRows {
			return nil, fail(connect.CodeFailedPrecondition, reasonAiExportTooLarge)
		}
		r, _, err := scanAiRecord(pgx.CollectableRow(rows))
		if err != nil {
			return nil, internal(err)
		}
		if err := out.Write(aiUsageCSVRow(r)); err != nil {
			return nil, internal(err)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	if out.Flush(); out.Error() != nil {
		return nil, internal(out.Error())
	}
	now := s.d.Now()
	period := filter.period
	if period == "" {
		period = billingDay(now)
	}
	if err := s.auditAI(ctx, s.d.DB, now, aiAudit{action: "export", objectType: "export", objectID: "usage",
		new: struct {
			Filter map[string]string `json:"filter"`
			Rows   int               `json:"rows"`
		}{filter.shown, n}}); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.ExportAiUsageResponse{FileName: "ai-usage-internal-" + period + ".csv", Csv: file.Bytes()}, nil
}
