package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

func TestAiRateAndPriceHistory(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.admin(e.newAdmin("root"))
	if list, err := admin.ListAiExchangeRates(ctx, &dentalv1.ListAiExchangeRatesRequest{}); err != nil || list.GetTotalCount() != 0 || len(list.GetRates()) != 0 {
		t.Errorf("without a rate: %v, %v", list, err)
	}
	for _, rate := range []string{"900000", "912345.500000", "920000"} {
		if _, err := admin.SetAiExchangeRate(ctx, &dentalv1.SetAiExchangeRateRequest{UsdToRialDec: rate, Reason: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := admin.ListAiExchangeRates(ctx, &dentalv1.ListAiExchangeRatesRequest{PageSize: 2})
	if err != nil || first.GetTotalCount() != 3 || len(first.GetRates()) != 2 || first.GetRates()[0].GetUsdToRialDec() != "920000" ||
		first.GetRates()[1].GetUsdToRialDec() != "912345.5" || first.GetRates()[0].GetSetByName() == "" || first.GetRates()[0].GetValidFrom() == nil {
		t.Errorf("first page: %v, %v", first, err)
	}
	if second, err := admin.ListAiExchangeRates(ctx, &dentalv1.ListAiExchangeRatesRequest{Page: 2, PageSize: 2}); err != nil || len(second.GetRates()) != 1 || second.GetRates()[0].GetUsdToRialDec() != "900000" {
		t.Errorf("second page: %v, %v", second, err)
	}

	if _, err := admin.SetAiEnabled(ctx, &dentalv1.SetAiEnabledRequest{Enabled: true, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{"6", "7", "7", ""} { // the third refresh changes nothing, the last one has no price
		e.aiProvider.Models = provider.Catalogue{Models: []provider.Model{chatModel("m", "1.5", output)}}
		if _, err := admin.RefreshAiModels(ctx, &dentalv1.RefreshAiModelsRequest{ProviderId: "avalai"}); err != nil {
			t.Fatal(err)
		}
	}
	models, err := admin.ListAiModels(ctx, &dentalv1.ListAiModelsRequest{})
	if err != nil || len(models.GetModels()) != 1 {
		t.Fatalf("models: %v, %v", models, err)
	}
	res, err := admin.GetAiModel(ctx, &dentalv1.GetAiModelRequest{Id: models.GetModels()[0].GetId()})
	if err != nil {
		t.Fatal(err)
	}
	var outputs []string
	for _, price := range res.GetPriceHistory() {
		outputs = append(outputs, price.GetOutputUsdPerMtokDec())
	}
	if !slices.Equal(outputs, []string{"", "7", "6"}) || res.GetModel().GetModelId() != "m" || res.GetPriceHistory()[2].GetInputUsdPerMtokDec() != "1.5" ||
		!res.GetModel().GetPrice().GetValidFrom().AsTime().Equal(res.GetPriceHistory()[0].GetValidFrom().AsTime()) {
		t.Errorf("model with its prices: %v", res)
	}
	_, err = admin.GetAiModel(ctx, &dentalv1.GetAiModelRequest{Id: uuidBytes(randomUUID())})
	wantReason(t, "unknown model", err, reasonAiModelNotFound)
}

func TestListAiAuditRecords(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	admin := e.usageAdmin()
	owner := e.userID("owner")
	start := time.Now().Add(-time.Hour)
	e.exec(`INSERT INTO ai_audit (occurred_at, actor_type, action, object_type, old_value, new_value, reason)
		VALUES ($1, 'system', 'trip_kill_switch', 'limits', '{"ai_enabled": true}', '{"ai_enabled": false}', 'test')`, start)
	e.exec(`INSERT INTO ai_audit (occurred_at, actor_type, actor_id, actor_name, action, object_type, object_id, new_value)
		VALUES ($1, 'owner', $2, 'Dr. owner', 'disable', 'clinic', 'c1', '{"clinic_name": "Clinic A", "ai_enabled": false}')`, start.Add(time.Minute), optionalUUID(owner))
	if _, err := admin.UpdateAiOwner(ctx, &dentalv1.UpdateAiOwnerRequest{UserId: owner, AiEnabled: true, Reason: "wants to try it"}); err != nil {
		t.Fatal(err)
	}
	list := func(req *dentalv1.ListAiAuditRecordsRequest) []*dentalv1.AiAuditRecord {
		t.Helper()
		res, err := admin.ListAiAuditRecords(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if req.GetPageSize() == 0 && int(res.GetTotalCount()) != len(res.GetRecords()) {
			t.Errorf("total %d of %d", res.GetTotalCount(), len(res.GetRecords()))
		}
		return res.GetRecords()
	}
	all := list(&dentalv1.ListAiAuditRecordsRequest{})
	if len(all) != 3 {
		t.Fatalf("%d records, want 3: %v", len(all), all)
	}
	if r := all[0]; r.GetActor() != dentalv1.AiAuditActor_AI_AUDIT_ACTOR_ADMIN || r.GetObject() != dentalv1.AiAuditObject_AI_AUDIT_OBJECT_OWNER || r.GetObjectName() != "Dr. owner" ||
		r.GetReason() != "wants to try it" || len(r.GetActorId()) != 16 || r.GetNewValueJson() == "" || r.GetAction() != "update" {
		t.Errorf("by an administrator: %v", r)
	}
	if r := all[1]; r.GetActor() != dentalv1.AiAuditActor_AI_AUDIT_ACTOR_OWNER || r.GetObject() != dentalv1.AiAuditObject_AI_AUDIT_OBJECT_CLINIC || r.GetObjectName() != "Clinic A" || r.GetOldValueJson() != "" {
		t.Errorf("by an owner: %v", r)
	}
	if r := all[2]; r.GetActor() != dentalv1.AiAuditActor_AI_AUDIT_ACTOR_SYSTEM || len(r.GetActorId()) != 0 || r.GetObjectName() != "" || r.GetOldValueJson() != `{"ai_enabled": true}` {
		t.Errorf("by the system: %v", r)
	}
	for what, test := range map[string]struct {
		req  *dentalv1.ListAiAuditRecordsRequest
		want int
	}{
		"owner":        {&dentalv1.ListAiAuditRecordsRequest{ActorId: owner}, 1},
		"clinic":       {&dentalv1.ListAiAuditRecordsRequest{Object: dentalv1.AiAuditObject_AI_AUDIT_OBJECT_CLINIC}, 1},
		"model":        {&dentalv1.ListAiAuditRecordsRequest{Object: dentalv1.AiAuditObject_AI_AUDIT_OBJECT_MODEL}, 0},
		"from":         {&dentalv1.ListAiAuditRecordsRequest{From: timestamppb.New(start.Add(time.Second))}, 2},
		"to, excluded": {&dentalv1.ListAiAuditRecordsRequest{To: timestamppb.New(start.Add(time.Minute).Truncate(time.Microsecond))}, 1},
		"second page":  {&dentalv1.ListAiAuditRecordsRequest{Page: 2, PageSize: 2}, 1},
	} {
		if got := list(test.req); len(got) != test.want {
			t.Errorf("%s: %d records, want %d", what, len(got), test.want)
		}
	}
	_, err := admin.ListAiAuditRecords(ctx, &dentalv1.ListAiAuditRecordsRequest{From: timestamppb.New(start), To: timestamppb.New(start)})
	wantReason(t, "empty range", err, reasonInvalidArgument)
}

// The database's list of objects and the panel's must stay the same.
func TestAiAuditObjectsAreComplete(t *testing.T) {
	if len(aiAuditObjects) != len(dentalv1.AiAuditObject_name)-1 || len(aiAuditActors) != len(dentalv1.AiAuditActor_name)-1 {
		t.Error("an object or an actor of the audit has no name")
	}
}
