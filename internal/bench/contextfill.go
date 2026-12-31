package bench

// The context_fill phase (B8, slice F1): a conversation that fills the
// model's context to a share of its size with generated filler, one turn per
// mark, reading every machine's available memory after each turn, so the
// memory the context takes per token is measured rather than guessed. The
// last turn asks back the facts planted in the filler. A stop line keeps the
// machines safe: before a turn, a machine that would fall below it with the
// turn's expected growth stops the step; during a turn, a sample below it
// cuts the turn off. The step then fails, and the model is unloaded.

import (
	"fmt"
	"strconv"
	"strings"
)

// FillResult is what a context_fill phase filled and read.
type FillResult struct {
	Ctx int `json:"ctx"`
	// CtxServed is the context per slot the model server itself reports
	// (/props, read by the scheduler after the load), checked before the
	// first turn; nil when the scheduler does not know it. CtxNote is what
	// the scheduler says about the context (the instance's or the plan's
	// ctx_note).
	CtxServed *int   `json:"ctx_served,omitempty"`
	CtxNote   string `json:"ctx_note,omitempty"`
	Parallel  int    `json:"parallel,omitempty"`
	FillPct   int    `json:"fill_pct"`
	MarksPct  []int  `json:"marks_pct"`
	Seed      int64  `json:"seed"`
	// The filler as sent (its hash covers the paragraphs in order, joined by a blank line).
	FillerSHA256 string `json:"filler_sha256"`
	FillerChars  int    `json:"filler_chars"`
	// TemplateTokens is what the chat template added to the first turn
	// (its prompt tokens less the tokenizer's count of its text).
	TemplateTokens *int `json:"template_tokens,omitempty"`
	StopLineMiB    int  `json:"stop_available_mib"`
	// TargetTokens is fill_pct of the context; ReachedTokens the tokens held
	// after the last turn that finished.
	TargetTokens  int    `json:"target_tokens"`
	ReachedTokens int    `json:"reached_tokens"`
	Recall        int    `json:"recall"` // facts planted and asked back
	RecallCorrect *int   `json:"recall_correct,omitempty"`
	Answer        string `json:"answer,omitempty"` // the last turn's answer (first 2,000 characters)
	// FinishReason and ReasoningChars are the last turn's finish_reason and
	// the length of its reasoning_content; RecallNote says why a recall is
	// not a result (the answer was cut while the model was thinking).
	FinishReason   string `json:"finish_reason,omitempty"`
	ReasoningChars int    `json:"reasoning_chars"`
	RecallNote     string `json:"recall_note"`
	// GrowthFloorKiBPerToken is the growth per token the stop check assumes
	// before a turn (a machine's own reading in this run raises it there);
	// GrowthFloorBasis says where it came from (fillGrowthFloor).
	GrowthFloorKiBPerToken float64 `json:"growth_floor_kib_per_token"`
	GrowthFloorBasis       string  `json:"growth_floor_basis"`
	// StoppedBecause says why the phase stopped before the target (empty: it got there).
	// SettleHoldMS is the hold asked after the load before the first turn
	// (settle_s, else the scheduler's free_average_window); SettleHeldMS how
	// long it took until the "before" reading (the hold and the wait for a
	// report newer than its end).
	SettleHoldMS   int64      `json:"settle_hold_ms"`
	SettleHeldMS   int64      `json:"settle_held_ms"`
	StoppedBecause string     `json:"stopped_because,omitempty"`
	Marks          []FillMark `json:"marks"`
}

// FillMark is one turn: the tokens held after it and every machine's memory.
type FillMark struct {
	Pct    int `json:"pct"`
	Target int `json:"target_tokens"`
	// TokensHeld is the prompt (processed and reused) and the answer;
	// PromptTokens the prompt alone.
	TokensHeld   int      `json:"tokens_held"`
	PromptTokens int      `json:"prompt_tokens"`
	PromptN      int      `json:"prompt_n"`
	CacheN       int      `json:"cache_n"`
	PredictedN   int      `json:"predicted_n"`
	PrefillTPS   float64  `json:"prefill_tps,omitempty"`
	TTFTMS       *float64 `json:"ttft_ms,omitempty"`
	WallMS       float64  `json:"wall_ms"`
	Status       int      `json:"status"`
	// TurnStartedAt and TurnEndedAt bound the turn (UTC, ms): "lowest" counts
	// the reports taken between them, "after" is a report newer than the end.
	TurnStartedAt string     `json:"turn_started_at,omitempty"`
	TurnEndedAt   string     `json:"turn_ended_at,omitempty"`
	Error         string     `json:"error,omitempty"`
	Nodes         []FillNode `json:"nodes"`
}

// FillNode is a machine's available memory at a mark: at the phase's start
// (Before), after the turn (After) and the lowest seen during it. Growth is
// Before less After for a machine the model uses, and KiBPerToken that
// growth over the tokens held.
type FillNode struct {
	ID          string   `json:"id"`
	Node        string   `json:"node"`
	InUse       bool     `json:"in_use"`
	Kind        string   `json:"kind,omitempty"`
	BeforeMiB   *int64   `json:"before_mib,omitempty"`
	AfterMiB    *int64   `json:"after_mib,omitempty"`
	LowestMiB   *int64   `json:"lowest_mib,omitempty"`
	GrowthMiB   *int64   `json:"growth_mib,omitempty"`
	KiBPerToken *float64 `json:"kib_per_token,omitempty"`
	// When the agent took the before and after figures (its report; UTC, ms),
	// and how long the mark waited after the turn's end for that report.
	BeforeSampledAt string `json:"before_sampled_at,omitempty"`
	AfterSampledAt  string `json:"after_sampled_at,omitempty"`
	// BeforeReadAfter and AfterReadAfter: the figure was certainly read after
	// this time (the report before it reached the scheduler then, less a GPU
	// figure's age). after_sampled_at is when its report reached the scheduler.
	BeforeReadAfter string   `json:"before_read_after,omitempty"`
	AfterReadAfter  string   `json:"after_read_after,omitempty"`
	AfterWaitMS     *float64 `json:"after_wait_ms,omitempty"`
	// SamplesDuringTurn is how many reports were taken inside the turn
	// (zero is said); LowestMiB is the lowest of them, absent when none.
	SamplesDuringTurn int `json:"samples_during_turn"`
	// Stale: no report newer than the turn's end came within two report
	// intervals (or the before figure was not newer than the hold); growth
	// and KiB per token are then not given.
	Stale       bool   `json:"stale,omitempty"`
	StaleReason string `json:"stale_reason,omitempty"`
	// NoSampleTime: the figure has no sample time (the scheduler's own
	// machine, a GPU machine without one): it cannot be checked fresh, so
	// growth and KiB per token are not given; it is not stale.
	NoSampleTime bool `json:"no_sample_time,omitempty"`
}

// kibStr writes a KiB-per-token figure as stored (9.73, 12).
func kibStr(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// groupInt writes n with thousands separators (12,345).
func groupInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// fillRows are the measurement rows of a context_fill phase: per finished
// mark the tokens held, the turn's speed, and each used machine's growth.
func fillRows(p *PhaseResult, add func(*PhaseResult, string, float64, string, func(*Measurement)), afterLoad func(*Measurement), cond func(...any) func(*Measurement)) {
	f := p.Fill
	if f == nil {
		return
	}
	for k, mk := range f.Marks {
		if mk.Status != 200 {
			continue
		}
		turn := k + 1
		mod := func(m *Measurement) {
			m.Subject, m.Seq = fmt.Sprintf("fill %d%%", mk.Pct), turn
			afterLoad(m)
			cond("fill_pct", mk.Pct, "ctx", f.Ctx)(m)
		}
		add(p, "fill_tokens", float64(mk.TokensHeld), "tokens", mod)
		add(p, "prompt_tokens", float64(mk.PromptTokens), "tokens", mod)
		if mk.TTFTMS != nil {
			add(p, "ttft_ms", *mk.TTFTMS, "ms", mod)
		}
		if mk.PrefillTPS > 0 {
			add(p, "prefill_tps", mk.PrefillTPS, "tok/s", mod)
		}
		add(p, "wall_ms", mk.WallMS, "ms", mod)
		for _, n := range mk.Nodes {
			if !n.InUse {
				continue
			}
			node, kind := n.Node, n.Kind
			if kind == "" {
				kind = MemKindSystem
			}
			nmod := func(m *Measurement) { mod(m); m.Node = node; cond("memory", kind)(m) }
			if n.GrowthMiB != nil {
				add(p, "fill_growth_mib", float64(*n.GrowthMiB), "MiB", nmod)
			}
			if n.KiBPerToken != nil {
				add(p, "fill_kib_per_token", *n.KiBPerToken, "KiB", nmod)
			}
		}
	}
	if f.RecallCorrect != nil {
		of := float64(f.Recall)
		add(p, "recall_correct", float64(*f.RecallCorrect), "count", func(m *Measurement) {
			m.Of, m.Subject = &of, "recall"
			afterLoad(m)
			cond("fill_pct", f.FillPct, "ctx", f.Ctx)(m)
		})
	}
}

// fillMD writes a context_fill phase's readings: the settings, one row per
// mark and machine, and how it ended.
func fillMD(b *strings.Builder, f *FillResult) {
	fmt.Fprintf(b, "Context %s tokens, filled to %d %% (%s tokens): reached %s. Filler: seed %d, %s characters, sha256 `%s`. Stop line %s MiB. Settle hold %s s (%s s until the first reading).\n\n",
		groupInt(int64(f.Ctx)), f.FillPct, groupInt(int64(f.TargetTokens)), groupInt(int64(f.ReachedTokens)), f.Seed, groupInt(int64(f.FillerChars)), f.FillerSHA256, groupInt(int64(f.StopLineMiB)),
		fmtNum(float64(f.SettleHoldMS)/1000), fmtNum(float64(f.SettleHeldMS)/1000))
	if f.CtxServed != nil || f.CtxNote != "" {
		served := "not known"
		if f.CtxServed != nil {
			served = groupInt(int64(*f.CtxServed)) + " tokens per slot"
		}
		fmt.Fprintf(b, "Model server context: %s", served)
		if f.CtxNote != "" {
			fmt.Fprintf(b, " (%s)", mdCell(f.CtxNote))
		}
		b.WriteString(".\n\n")
	}
	b.WriteString("| Mark | Tokens held | Prefill tok/s | Machine | In use | Before MiB | After MiB | Lowest MiB | Growth MiB | KiB per token | Samples in turn |\n|---|---|---|---|---|---|---|---|---|---|---|\n")
	opt := func(v *int64) string {
		if v == nil {
			return ""
		}
		return groupInt(*v)
	}
	for _, m := range f.Marks {
		held := groupInt(int64(m.TokensHeld))
		if m.Status != 200 {
			held = "cut off"
		}
		if len(m.Nodes) == 0 {
			fmt.Fprintf(b, "| %d %% | %s | %s | | | | | | | | |\n", m.Pct, held, fmtNum(m.PrefillTPS))
		}
		for _, n := range m.Nodes {
			kib := ""
			if n.KiBPerToken != nil {
				kib = fmtNum(*n.KiBPerToken)
			}
			growth := opt(n.GrowthMiB)
			if n.Stale {
				growth, kib = "stale", "stale"
			} else if n.NoSampleTime {
				growth, kib = "no sample time", "no sample time"
			}
			fmt.Fprintf(b, "| %d %% | %s | %s | %s | %v | %s | %s | %s | %s | %s | %d |\n", m.Pct, held, fmtNum(m.PrefillTPS), mdCell(n.Node), n.InUse,
				opt(n.BeforeMiB), opt(n.AfterMiB), opt(n.LowestMiB), growth, kib, n.SamplesDuringTurn)
		}
	}
	b.WriteString("\n")
	if f.RecallCorrect != nil {
		fmt.Fprintf(b, "Recall: %d of %d planted facts given back right.\n\n", *f.RecallCorrect, f.Recall)
	}
	if f.RecallNote != "" {
		fmt.Fprintf(b, "Recall note: %s.\n\n", mdCell(f.RecallNote))
	}
	if f.GrowthFloorBasis != "" {
		fmt.Fprintf(b, "Stop check: before each turn every machine in use must keep the stop line with the turn's tokens at %s KiB per token (%s), or at the machine's own reading in this run when higher.\n\n",
			kibStr(f.GrowthFloorKiBPerToken), mdCell(f.GrowthFloorBasis))
	}
	if f.StoppedBecause != "" {
		fmt.Fprintf(b, "Stopped: %s.\n\n", mdCell(f.StoppedBecause))
	}
}
