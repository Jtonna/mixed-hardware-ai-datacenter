package benchspec

// The context_fill phase (B8): a conversation that fills the model's
// context to a chosen share with generated filler. This version does not run
// the phase (internal/bench/cannotrun.go). Stored definitions and results
// stay readable.

// Limits and defaults of a context_fill phase.
const (
	DefaultFillPct       = 90
	MaxFillPct           = 95
	DefaultRecall        = 8
	MaxRecall            = 32
	DefaultStopAvailMiB  = 2000
	MinStopAvailMiB      = 500
	MaxStopAvailMiB      = 1 << 20
	DefaultFillAnswerTok = 128
	MaxFillAnswerTok     = 1024
	DefaultFillSeed      = 1
	MaxSettleS           = 600
)

func validateContextFill(p *Phase, w func(string, ...any)) {
	if p.FillPct != nil && (*p.FillPct < 1 || *p.FillPct > MaxFillPct) {
		w("fill_pct must be 1 to %d", MaxFillPct)
	}
	for i, m := range p.MarksPct {
		if m < 1 || m > MaxFillPct {
			w("marks_pct values must be 1 to %d", MaxFillPct)
			break
		}
		if i > 0 && m <= p.MarksPct[i-1] {
			w("marks_pct must rise")
			break
		}
	}
	if len(p.MarksPct) > MaxTurns {
		w("marks_pct: at most %d", MaxTurns)
	}
	if p.FillPct != nil && len(p.MarksPct) > 0 && p.MarksPct[len(p.MarksPct)-1] != *p.FillPct {
		w("the last of marks_pct must be fill_pct (%d)", *p.FillPct)
	}
	if p.Recall != nil && (*p.Recall < 0 || *p.Recall > MaxRecall) {
		w("recall must be 0 to %d", MaxRecall)
	}
	if p.StopAvailableMiB != nil && (*p.StopAvailableMiB < MinStopAvailMiB || *p.StopAvailableMiB > MaxStopAvailMiB) {
		w("stop_available_mib must be %d to %d", MinStopAvailMiB, MaxStopAvailMiB)
	}
	if p.SettleS != nil && (*p.SettleS < 0 || *p.SettleS > MaxSettleS) {
		w("settle_s must be 0 to %d", MaxSettleS)
	}
	if p.MaxTokens < 0 || p.MaxTokens > MaxFillAnswerTok {
		w("max_tokens must be 1 to %d (the last turn's answer)", MaxFillAnswerTok)
	}
}
