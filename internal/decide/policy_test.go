package decide

import (
	"testing"

	"github.com/kamushadenes/cpa-plugin-auto-router/internal/table"
)

const (
	orcaProvider = "openai-compatible-orcarouter"
	pctBench     = "terminal-bench-4"
)

func testPolicy() *Policy {
	return &Policy{
		Subscriptions: map[string]string{"openai": "codex", "anthropic": "claude"},
		OpenOwner:     "orcarouter",
		OpenProvider:  orcaProvider,
	}
}

func owned(m table.Model, owner string, open bool) table.Model {
	m.Owner, m.Open = owner, open
	return m
}

func sub(tier string, cost float64, owner string, sc map[string][]table.Score) table.Model {
	return owned(mk(tier, cost, sc), owner, false)
}

func openModel(tier string, cost float64, sc map[string][]table.Score) table.Model {
	return owned(mk(tier, cost, sc), "orcarouter", true)
}

func pct(value, margin float64) map[string][]table.Score { return s(pctBench, "high", value, margin) }

func choose(t *testing.T, models map[string]table.Model, difficulty string, mutate func(*Input)) Choice {
	t.Helper()
	in := Input{Table: tbl(models), Category: "agentic-terminal", Difficulty: difficulty, Policy: testPolicy()}
	if mutate != nil {
		mutate(&in)
	}
	c, err := Choose(in)
	if err != nil {
		t.Fatalf("choose: %v", err)
	}
	return c
}

func TestPolicyPrefersSubscriptionOverBetterScoredPaidModels(t *testing.T) {
	c := choose(t, map[string]table.Model{
		"sub":    sub("mid", 20, "anthropic", pct(50, 1)),
		"open":   openModel("mid", 1, pct(60, 1)),                // 10 points: not enough
		"vendor": sub("mid", 1, "some-other-vendor", pct(99, 1)), // another paid route is never used
	}, Routine, nil)
	if c.Model != "sub" || c.Route != RouteSubscription || c.Provider != "claude" || c.Benchmark != pctBench {
		t.Fatalf("%+v", c)
	}
}

func TestPolicyOpenModelNeedsALargeGapAboveCombinedUncertainty(t *testing.T) {
	cases := []struct {
		name          string
		open          float64
		subMargin     float64
		openMargin    float64
		wantOpenRoute bool
	}{
		{"exactly the limit", 65, 1, 1, true},
		{"just under the limit", 64.99, 1, 1, false},
		{"big gap hidden by uncertainty", 70, 10, 10.5, false},
		{"gap equal to uncertainty is not above it", 70, 10, 10, false},
		{"big gap", 80, 1, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := choose(t, map[string]table.Model{
				"sub":  sub("mid", 20, "openai", pct(50, tc.subMargin)),
				"open": openModel("mid", 1, pct(tc.open, tc.openMargin)),
			}, Routine, nil)
			if (c.Model == "open") != tc.wantOpenRoute {
				t.Fatalf("%+v", c)
			}
			if c.Model == "open" && (c.Route != RouteOpen || c.Provider != orcaProvider) {
				t.Fatalf("open route must force the Orca provider: %+v", c)
			}
			if c.Model == "sub" && (c.Route != RouteSubscription || c.Provider != "codex") {
				t.Fatalf("%+v", c)
			}
		})
	}
}

func TestPolicyGapIsConfigurableAndScaleAware(t *testing.T) {
	models := map[string]table.Model{
		"sub":  sub("mid", 20, "openai", pct(50, 0)),
		"open": openModel("mid", 1, pct(55, 0)),
	}
	if c := choose(t, models, Routine, nil); c.Model != "sub" {
		t.Fatalf("default limit must keep the subscription: %+v", c)
	}
	if c := choose(t, models, Routine, func(in *Input) { in.Policy.OpenGap = 5 }); c.Model != "open" {
		t.Fatalf("a 5 point limit must allow the open model: %+v", c)
	}
	fraction := tbl(map[string]table.Model{
		"sub":  sub("mid", 20, "openai", pct(0.50, 0)),
		"open": openModel("mid", 1, pct(0.66, 0)),
	})
	fraction.Benchmarks[pctBench] = struct{ Source, Unit string }{"test", "fraction"}
	in := Input{Table: fraction, Category: "agentic-terminal", Difficulty: Routine, Policy: testPolicy()}
	if c, err := Choose(in); err != nil || c.Model != "open" {
		t.Fatalf("a 0.16 lead on a 0 to 1 scale beats the 0.15 limit: %+v %v", c, err)
	}
	fraction.Models["open"] = openModel("mid", 1, pct(0.64, 0))
	if c, err := Choose(in); err != nil || c.Model != "sub" {
		t.Fatalf("a 0.14 lead on a 0 to 1 scale must keep the subscription: %+v %v", c, err)
	}
}

func TestPolicyGapNeedsTheSameBenchmarkAndAComparableScale(t *testing.T) {
	// the open model is far ahead, but on a benchmark the subscription was never measured on
	c := choose(t, map[string]table.Model{
		"sub":  sub("mid", 20, "openai", s("arena-coding", "high", 1000, 1)),
		"open": openModel("mid", 1, pct(99, 1)),
	}, Routine, nil)
	if c.Model != "sub" {
		t.Fatalf("scores must not be compared across benchmarks: %+v", c)
	}
	// same benchmark, huge lead, but Elo points are not percentage points
	c = choose(t, map[string]table.Model{
		"sub":  sub("mid", 20, "openai", s("arena-coding", "high", 1000, 1)),
		"open": openModel("mid", 1, s("arena-coding", "high", 1400, 1)),
	}, Routine, func(in *Input) { in.Category = "webdev" })
	if c.Model != "sub" {
		t.Fatalf("Elo scores have no known comparable scale: %+v", c)
	}
}

func TestPolicyComparesWithTheBestSubscriptionNotAMediocreOne(t *testing.T) {
	c := choose(t, map[string]table.Model{
		"weak":   sub("mid", 1, "openai", pct(40, 1)),
		"strong": sub("mid", 9, "anthropic", pct(55, 1)),
		"open":   openModel("mid", 1, pct(58, 1)), // 18 over weak, 3 over strong
	}, Routine, nil)
	if c.Model != "strong" {
		t.Fatalf("%+v", c)
	}
}

func TestPolicyTrivialLooksForASubscriptionInMidBeforeUsingAnOpenFlashModel(t *testing.T) {
	models := map[string]table.Model{
		"flash-open": openModel("flash", 0.1, pct(55, 1)),
		"mid-sub":    sub("mid", 5, "openai", pct(50, 1)),
	}
	c := choose(t, models, Trivial, nil)
	if c.Model != "mid-sub" || c.Tier != "mid" || c.Reason != "tier-raised" || c.Thinking != "low" {
		t.Fatalf("%+v", c)
	}
}

func TestPolicyTwoSubscriptionsRankLikeBefore(t *testing.T) {
	models := map[string]table.Model{
		"claude": sub("top", 30, "anthropic", pct(60, 3)),
		"gpt":    sub("top", 10, "openai", pct(58, 3)), // inside the margin: cheaper wins
	}
	if c := choose(t, models, Hard, nil); c.Model != "gpt" || c.Provider != "codex" {
		t.Fatalf("%+v", c)
	}
	models["gpt"] = sub("top", 10, "openai", pct(50, 1))
	if c := choose(t, models, Hard, nil); c.Model != "claude" || c.Provider != "claude" {
		t.Fatalf("%+v", c)
	}
}

func TestPolicyExclusionAndCooldownMoveToTheNextSubscriptionThenToOpen(t *testing.T) {
	models := map[string]table.Model{
		"sub-a": sub("mid", 5, "openai", pct(60, 1)),
		"sub-b": sub("mid", 6, "anthropic", pct(50, 1)),
		"open":  openModel("mid", 1, pct(52, 1)),
	}
	c := choose(t, models, Routine, func(in *Input) { in.Exclude = func(m string) bool { return m == "sub-a" } })
	if c.Model != "sub-b" {
		t.Fatalf("an excluded subscription gives way to the next one: %+v", c)
	}
	c = choose(t, models, Routine, func(in *Input) { in.Available = func(m string) bool { return m == "open" } })
	if c.Model != "open" || c.Route != RouteOpen {
		t.Fatalf("with every subscription cooling down the scored open model serves: %+v", c)
	}
}

func TestPolicyImageAndContextFilterSubscriptionsBeforeOpenFallback(t *testing.T) {
	models := map[string]table.Model{
		"blind-sub": withWindow(sub("mid", 5, "openai", pct(60, 1)), 200_000),
		"open":      withWindow(owned(mkv("mid", 1, true, pct(50, 1)), "orcarouter", true), 1_000_000),
	}
	if c := choose(t, models, Routine, func(in *Input) { in.HasImage = true }); c.Model != "open" {
		t.Fatalf("no subscription with vision: %+v", c)
	}
	if c := choose(t, models, Routine, func(in *Input) { in.EstTokens = 500_000 }); c.Model != "open" {
		t.Fatalf("no subscription window fits: %+v", c)
	}
	if c := choose(t, models, Routine, nil); c.Model != "blind-sub" {
		t.Fatalf("%+v", c)
	}
}

func TestPolicyNeverUsesRoutesItCannotProve(t *testing.T) {
	models := map[string]table.Model{
		// the id looks like a subscription model but another owner serves it
		"gpt-6.3-astra":        owned(mk("top", 1, pct(99, 1)), "orcarouter", false),
		"openai/gpt-6.3-astra": owned(mk("top", 1, pct(99, 1)), "some-gateway", false),
		// open weights, but listed by another provider than the one the policy forces
		"mimo-v2.5-pro": owned(mk("top", 1, pct(99, 1)), "opencode-go", true),
		"no-owner":      mk("top", 1, pct(99, 1)),
	}
	if _, err := Choose(Input{Table: tbl(models), Category: "agentic-terminal", Difficulty: Hard, Policy: testPolicy()}); err == nil {
		t.Fatal("no eligible route must fail closed")
	}
	models["real"] = sub("top", 50, "openai", pct(10, 1))
	if c := choose(t, models, Hard, nil); c.Model != "real" {
		t.Fatalf("%+v", c)
	}
	closed := testPolicy()
	closed.OpenProvider = ""
	open := map[string]table.Model{"open": openModel("mid", 1, pct(90, 1))}
	if _, err := Choose(Input{Table: tbl(open), Difficulty: Routine, Policy: closed}); err == nil {
		t.Fatal("an open route without a configured provider must fail closed")
	}
}

func TestPolicyUnscoredModelsAreReserveOnlyEvenWhenSubscribed(t *testing.T) {
	models := map[string]table.Model{
		"scored-sub":   sub("mid", 20, "openai", pct(30, 1)),
		"unscored-sub": sub("mid", 1, "anthropic", nil),
		"open":         openModel("mid", 0.1, pct(90, 1)),
	}
	if c := choose(t, models, Routine, nil); c.Model != "open" {
		// 60 points ahead of the only scored subscription
		t.Fatalf("%+v", c)
	}
	delete(models, "open")
	if c := choose(t, models, Routine, nil); c.Model != "scored-sub" {
		t.Fatalf("a cheaper unscored subscription must not win: %+v", c)
	}
	delete(models, "scored-sub")
	if c := choose(t, models, Routine, nil); c.Model != "unscored-sub" || c.Reason != "fallback-unscored" {
		t.Fatalf("the reserve serves when nothing is scored: %+v", c)
	}
	// an available unscored subscription keeps the work off paid open routes
	models["open"] = openModel("mid", 0.1, pct(90, 1))
	if c := choose(t, models, Routine, nil); c.Model != "unscored-sub" {
		t.Fatalf("%+v", c)
	}
	delete(models, "unscored-sub")
	if c := choose(t, models, Routine, nil); c.Model != "open" {
		t.Fatalf("%+v", c)
	}
	models["open"] = openModel("mid", 0.1, nil)
	if c := choose(t, models, Routine, nil); c.Model != "open" || c.Reason != "fallback-unscored" {
		t.Fatalf("an unscored open model is a last reserve: %+v", c)
	}
}

func TestPolicyExtractionNeverPaysForAPriceAdvantage(t *testing.T) {
	models := map[string]table.Model{
		"sub-dear":  sub("mid", 20, "openai", pct(30, 1)),
		"sub-cheap": sub("mid", 5, "anthropic", pct(10, 1)),
		"open":      openModel("mid", 0.01, pct(95, 1)),
	}
	c := choose(t, models, Routine, func(in *Input) { in.Category = "extraction" })
	if c.Model != "sub-cheap" || c.Route != RouteSubscription {
		t.Fatalf("%+v", c)
	}
	c = choose(t, models, Routine, func(in *Input) {
		in.Category = "extraction"
		in.Exclude = func(m string) bool { return m != "open" }
	})
	if c.Model != "open" {
		t.Fatalf("an open model serves extraction only when no subscription can: %+v", c)
	}
}

func TestUnscoredNeverWinsByPriceWithoutAPolicy(t *testing.T) {
	models := map[string]table.Model{
		"scored":   mk("mid", 60, s("arena-coding", "", 1500, 5)),
		"unscored": mk("mid", 1, nil),
	}
	for _, category := range []string{"extraction", "webdev", "writing"} {
		c, err := Choose(Input{Table: tbl(models), Category: category, Difficulty: Routine})
		if err != nil || c.Model != "scored" {
			t.Fatalf("%s: %+v %v", category, c, err)
		}
	}
	// a scored model one tier up still beats an unscored one in the starting tier
	models["top"] = mk("top", 90, s("arena-coding", "", 1400, 5))
	delete(models, "scored")
	c, err := Choose(Input{Table: tbl(models), Category: "webdev", Difficulty: Routine})
	if err != nil || c.Model != "top" || c.Reason != "tier-raised" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestPolicyAppliesOnlyToTablesThatCarryOwners(t *testing.T) {
	p := testPolicy()
	if p.Applies(tbl(map[string]table.Model{"a": mk("mid", 1, nil)})) {
		t.Fatal("an old table has no owner data: the policy must not apply")
	}
	if !p.Applies(tbl(map[string]table.Model{"a": sub("mid", 1, "openai", nil)})) {
		t.Fatal("a table with owners must apply the policy")
	}
}

func TestNextReplacesAPaidStickyModelButKeepsSubscriptions(t *testing.T) {
	models := map[string]table.Model{
		"paid": owned(mk("mid", 1, pct(70, 1)), "some-gateway", false),
		"sub":  sub("mid", 9, "anthropic", pct(60, 1)),
	}
	in := Input{Table: tbl(models), Category: "agentic-terminal", Difficulty: Routine, Policy: testPolicy()}
	d, err := Next(in, State{Difficulty: Routine, Model: "paid", Thinking: "high", Tier: "mid"}, true)
	if err != nil || d.Reason != "model-gone" || d.Model != "sub" || d.Provider != "claude" {
		t.Fatalf("%+v %v", d, err)
	}
	d, err = Next(in, State{Difficulty: Routine, Model: "sub", Thinking: "high", Tier: "mid"}, true)
	if err != nil || d.Reason != "keep" || d.Model != "sub" || d.Route != RouteSubscription || d.Provider != "claude" {
		t.Fatalf("a kept subscription still names its provider: %+v %v", d, err)
	}
}

func TestNextKeepsAnOpenStickyModelOnlyWhileTheGapStillHolds(t *testing.T) {
	models := map[string]table.Model{
		"sub":  sub("mid", 9, "anthropic", pct(50, 1)),
		"open": openModel("mid", 1, pct(70, 1)),
	}
	prev := State{Difficulty: Routine, Model: "open", Thinking: "high", Tier: "mid"}
	in := Input{Table: tbl(models), Category: "agentic-terminal", Difficulty: Routine, Policy: testPolicy()}
	if d, err := Next(in, prev, true); err != nil || d.Reason != "keep" || d.Model != "open" || d.Provider != orcaProvider {
		t.Fatalf("%+v %v", d, err)
	}
	models["open"] = openModel("mid", 1, pct(60, 1))
	in.Table = tbl(models)
	d, err := Next(in, prev, true)
	if err != nil || d.Reason != "model-gone" || d.Model != "sub" {
		t.Fatalf("a small lead no longer justifies the paid route: %+v %v", d, err)
	}
	// the Jev-unavailable path keeps sessions too, but never on a route the policy dropped
	if d, err = Next(in, prev, false); err != nil || d.Model != "sub" {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestNextFailoverSkipsFailedSubscriptionsThenUsesOpen(t *testing.T) {
	models := map[string]table.Model{
		"sub-a": sub("top", 9, "openai", pct(60, 1)),
		"sub-b": sub("top", 9, "anthropic", pct(59, 1)),
		"open":  openModel("top", 1, pct(58, 1)),
	}
	failed := map[string]bool{"sub-a": true}
	in := Input{
		Table: tbl(models), Category: "agentic-terminal", Difficulty: Hard, Policy: testPolicy(),
		Available: func(m string) bool { return !failed[m] },
		Exclude:   func(m string) bool { return failed[m] },
	}
	prev := State{Difficulty: Hard, Model: "sub-a", Thinking: "xhigh", Tier: "top"}
	d, err := Next(in, prev, true)
	if err != nil || d.Model != "sub-b" {
		t.Fatalf("%+v %v", d, err)
	}
	failed["sub-b"] = true
	d, err = Next(in, prev, true)
	if err != nil || d.Model != "open" || d.Route != RouteOpen {
		t.Fatalf("%+v %v", d, err)
	}
}
