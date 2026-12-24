package service

import (
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	dentalv1 "dental-server/gen/dental/v1"
)

// aiTestLimits are the defaults of the database, without the amounts the client sets.
func aiTestLimits(change func(*dentalv1.AiLimits)) *dentalv1.AiLimits {
	l := &dentalv1.AiLimits{
		BudgetWarningPercent: 80, TurnsPerMinutePerUser: 6, ConcurrentTurnsPerInstallation: 2, MaxProviderCallsPerTurn: 10,
		MaxToolCallsPerTurn: 8, MaxImagesPerTurn: 3, MaxAudioPerTurn: 1, TurnTimeLimit: durationpb.New(110 * time.Second),
		MaxOutputTokensPerCall: 4096, OverdueDays: 15, SpendCheckIntervalMinutes: 15, ProviderRateBandPercent: 20,
	}
	if change != nil {
		change(l)
	}
	return l
}

func TestAiLimitRanges(t *testing.T) {
	big := proto.Int64(1 << 40)
	for name, change := range map[string]func(*dentalv1.AiLimits){
		"defaults": nil,
		"lowest": func(l *dentalv1.AiLimits) {
			l.BudgetWarningPercent, l.TurnsPerMinutePerUser, l.ConcurrentTurnsPerInstallation, l.MaxProviderCallsPerTurn = 1, 1, 1, 1
			l.MaxToolCallsPerTurn, l.MaxImagesPerTurn, l.MaxAudioPerTurn, l.TurnTimeLimit = 0, 0, 0, durationpb.New(5*time.Second)
			l.MaxOutputTokensPerCall, l.OverdueDays, l.SpendCheckIntervalMinutes, l.ProviderRateBandPercent = 256, 1, 5, 1
			l.DefaultMonthlyBudgetRials, l.DailyCostCapRials = proto.Int64(0), proto.Int64(1)
			l.SpendAlarmMarginRials, l.BalanceFloorRials, l.UnexplainedSpendTripRials = proto.Int64(0), proto.Int64(0), proto.Int64(1)
		},
		"highest": func(l *dentalv1.AiLimits) {
			l.BudgetWarningPercent, l.TurnsPerMinutePerUser, l.ConcurrentTurnsPerInstallation, l.MaxProviderCallsPerTurn = 100, 600, 50, 20
			l.MaxToolCallsPerTurn, l.MaxImagesPerTurn, l.MaxOutputTokensPerCall, l.OverdueDays = 50, 4, 32768, 365
			l.SpendCheckIntervalMinutes, l.ProviderRateBandPercent, l.MinStatementRials = 120, 100, *big
			l.DefaultMonthlyBudgetRials, l.DailyCostCapRials = big, big
		},
	} {
		if _, ok := aiLimitsFrom(aiTestLimits(change), aiLimitsRow{}); !ok {
			t.Errorf("%s: refused", name)
		}
	}
	for name, change := range map[string]func(*dentalv1.AiLimits){
		"nothing sent":       func(l *dentalv1.AiLimits) { proto.Reset(l) },
		"warning 0":          func(l *dentalv1.AiLimits) { l.BudgetWarningPercent = 0 },
		"warning 101":        func(l *dentalv1.AiLimits) { l.BudgetWarningPercent = 101 },
		"turns 0":            func(l *dentalv1.AiLimits) { l.TurnsPerMinutePerUser = 0 },
		"turns 601":          func(l *dentalv1.AiLimits) { l.TurnsPerMinutePerUser = 601 },
		"open turns 51":      func(l *dentalv1.AiLimits) { l.ConcurrentTurnsPerInstallation = 51 },
		"calls 0":            func(l *dentalv1.AiLimits) { l.MaxProviderCallsPerTurn = 0 },
		"calls 21":           func(l *dentalv1.AiLimits) { l.MaxProviderCallsPerTurn = 21 },
		"tools 51":           func(l *dentalv1.AiLimits) { l.MaxToolCallsPerTurn = 51 },
		"images 5":           func(l *dentalv1.AiLimits) { l.MaxImagesPerTurn = 5 },
		"audio 2":            func(l *dentalv1.AiLimits) { l.MaxAudioPerTurn = 2 },
		"no time":            func(l *dentalv1.AiLimits) { l.TurnTimeLimit = nil },
		"4 seconds":          func(l *dentalv1.AiLimits) { l.TurnTimeLimit = durationpb.New(4 * time.Second) },
		"over 110 seconds":   func(l *dentalv1.AiLimits) { l.TurnTimeLimit = durationpb.New(110*time.Second + 1) },
		"output 255":         func(l *dentalv1.AiLimits) { l.MaxOutputTokensPerCall = 255 },
		"output 32769":       func(l *dentalv1.AiLimits) { l.MaxOutputTokensPerCall = 32769 },
		"output 2^32-1":      func(l *dentalv1.AiLimits) { l.MaxOutputTokensPerCall = 1<<32 - 1 },
		"overdue 366":        func(l *dentalv1.AiLimits) { l.OverdueDays = 366 },
		"check every 4":      func(l *dentalv1.AiLimits) { l.SpendCheckIntervalMinutes = 4 },
		"band 101":           func(l *dentalv1.AiLimits) { l.ProviderRateBandPercent = 101 },
		"negative statement": func(l *dentalv1.AiLimits) { l.MinStatementRials = -1 },
		"negative budget":    func(l *dentalv1.AiLimits) { l.DefaultMonthlyBudgetRials = proto.Int64(-1) },
		"negative daily cap": func(l *dentalv1.AiLimits) { l.DailyCostCapRials = proto.Int64(-1) },
		"negative margin":    func(l *dentalv1.AiLimits) { l.SpendAlarmMarginRials = proto.Int64(-1) },
		"negative floor":     func(l *dentalv1.AiLimits) { l.BalanceFloorRials = proto.Int64(-1) },
		"trip at 0":          func(l *dentalv1.AiLimits) { l.UnexplainedSpendTripRials = proto.Int64(0) },
	} {
		if _, ok := aiLimitsFrom(aiTestLimits(change), aiLimitsRow{}); ok {
			t.Errorf("%s: accepted", name)
		}
	}
}

// An amount that is not sent keeps its value. Only the daily cap can be cleared, with 0.
func TestAiLimitsKeepAmounts(t *testing.T) {
	stored := aiLimitsRow{DefaultMonthlyBudgetRials: proto.Int64(5), DailyCostCapRials: proto.Int64(6)}
	next, ok := aiLimitsFrom(aiTestLimits(func(l *dentalv1.AiLimits) { l.DailyCostCapRials = proto.Int64(7) }), stored)
	if !ok || *next.DefaultMonthlyBudgetRials != 5 || *next.DailyCostCapRials != 7 || next.BalanceFloorRials != nil {
		t.Errorf("next = %+v, %v", next, ok)
	}
	if next, ok := aiLimitsFrom(aiTestLimits(func(l *dentalv1.AiLimits) { l.DailyCostCapRials = proto.Int64(0) }), stored); !ok || next.DailyCostCapRials != nil {
		t.Errorf("cap of 0: %v, %v", next.DailyCostCapRials, ok)
	}
}

func TestAiMissing(t *testing.T) {
	const (
		rate      = dentalv1.AiSetupItem_AI_SETUP_ITEM_EXCHANGE_RATE
		pricing   = dentalv1.AiSetupItem_AI_SETUP_ITEM_PRICING_POLICY
		threshold = dentalv1.AiSetupItem_AI_SETUP_ITEM_SPEND_THRESHOLDS
	)
	if got := aiMissing(aiLimitsRow{}, false, false); !reflect.DeepEqual(got, []dentalv1.AiSetupItem{rate, pricing, threshold}) {
		t.Errorf("nothing set: %v", got)
	}
	amount := proto.Int64(1)
	l := aiLimitsRow{SpendAlarmMarginRials: amount, BalanceFloorRials: amount}
	if got := aiMissing(l, true, true); !reflect.DeepEqual(got, []dentalv1.AiSetupItem{threshold}) {
		t.Errorf("one threshold open: %v", got)
	}
	l.UnexplainedSpendTripRials = amount
	if got := aiMissing(l, true, true); got != nil {
		t.Errorf("everything set: %v", got)
	}
}
