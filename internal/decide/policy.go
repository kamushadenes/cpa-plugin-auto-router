package decide

import (
	"errors"
	"sort"
	"strings"

	"github.com/kamushadenes/cpa-plugin-auto-router/internal/table"
)

const (
	RouteSubscription = "subscription"
	RouteOpen         = "open"

	// DefaultOpenGap is the lead, in points of a 0 to 100 scale (0.15 on a 0 to 1
	// scale), an open model needs over the best subscription before it is worth paying.
	DefaultOpenGap = 15.0
)

// Policy keeps automatic choices on subscription routes. Subscriptions maps a catalog
// owner (lower case) to the host provider key of its OAuth credentials. An open model
// is used only when it belongs to OpenOwner, is marked open in the table, and is
// served by OpenProvider; it replaces a subscription only for a large, measured lead.
// Every other model is not routed.
type Policy struct {
	Subscriptions map[string]string
	OpenOwner     string
	OpenProvider  string
	OpenGap       float64
}

// route classifies a table model: the route kind and the provider the host must be forced to.
func (p *Policy) route(m table.Model) (string, string) {
	if p == nil {
		return "", ""
	}
	owner := strings.ToLower(m.Owner)
	if provider := p.Subscriptions[owner]; provider != "" {
		return RouteSubscription, provider
	}
	if p.OpenOwner != "" && p.OpenProvider != "" && owner == p.OpenOwner && m.Open {
		return RouteOpen, p.OpenProvider
	}
	return "", ""
}

// Applies reports whether the table can tell routes apart. A table written before
// owners were recorded cannot, so the policy stays off rather than rejecting every model.
func (p *Policy) Applies(tb *table.Table) bool {
	if p == nil || tb == nil {
		return false
	}
	for _, m := range tb.Models {
		if m.Owner != "" {
			return true
		}
	}
	return false
}

// minGap is the lead an open model needs on a benchmark of the given unit, if the unit
// has a known comparable scale.
func (p *Policy) minGap(unit string) (float64, bool) {
	gap := p.OpenGap
	if gap <= 0 {
		gap = DefaultOpenGap
	}
	switch unit {
	case "pct":
		return gap, true
	case "fraction":
		return gap / 100, true
	}
	return 0, false
}

func (p *Policy) openEnabled() bool { return p.OpenOwner != "" && p.OpenProvider != "" }

func hasScores(m table.Model) bool {
	for _, rows := range m.Scores {
		if len(rows) > 0 {
			return true
		}
	}
	return false
}

func (in Input) stamp(c Choice) Choice {
	if in.Policy != nil && in.Table != nil {
		c.Route, c.Provider = in.Policy.route(in.Table.Models[c.Model])
	}
	return c
}

// policyKeeps reports whether a session may stay on a model it already holds: a
// subscription always, an open model only while the open rule would still pick one.
func (in Input) policyKeeps(m table.Model, tier, thinking string) bool {
	switch route, _ := in.Policy.route(m); route {
	case RouteSubscription:
		return true
	case RouteOpen:
		c, err := chooseAtOrAbove(in, tier, thinking)
		return err == nil && c.Route == RouteOpen
	}
	return false
}

type searcher struct {
	in       Input
	start    string
	thinking string

	contextFiltered bool
	overflowModel   string
	overflowWindow  int
}

func chooseAtOrAbove(in Input, startTier, thinking string) (Choice, error) {
	s := &searcher{in: in, start: startTier, thinking: thinking}
	if c, ok := s.choose(); ok {
		c.ContextFiltered = s.contextFiltered
		return in.stamp(c), nil
	}
	if s.contextFiltered && s.overflowModel != "" {
		return in.stamp(Choice{Model: s.overflowModel, Tier: in.Table.Models[s.overflowModel].Tier, Thinking: thinking, Reason: "context_overflow_risk", ContextFiltered: true}), nil
	}
	return Choice{}, errors.New("no candidate in any tier")
}

// choose tries the groups in order, each walking the tiers upward from the start tier:
// scored subscriptions (an open model replaces them only for a large measured lead),
// unscored subscriptions as a reserve, scored open models, unscored open models. Without
// a policy the groups are scored models, then unscored ones.
func (s *searcher) choose() (Choice, bool) {
	p := s.in.Policy
	kind := func(route string, scored bool) func(table.Model) bool {
		return func(m table.Model) bool {
			r, _ := p.route(m)
			return (p == nil || r == route) && hasScores(m) == scored
		}
	}
	if p == nil {
		if tier, ids := s.find(kind("", true)); len(ids) > 0 {
			return s.pick(tier, ids), true
		}
		return s.reserve(kind("", false))
	}
	if tier, ids := s.find(kind(RouteSubscription, true)); len(ids) > 0 {
		c := s.pick(tier, ids)
		if open, ok := s.openBeats(tier, ids); ok {
			return open, true
		}
		return c, true
	}
	if c, ok := s.reserve(kind(RouteSubscription, false)); ok {
		return c, true
	}
	if tier, ids := s.find(kind(RouteOpen, true)); len(ids) > 0 {
		return s.pick(tier, ids), true
	}
	return s.reserve(kind(RouteOpen, false))
}

// find returns the first tier, from the start tier up, with a candidate that passes
// accept, the filters and the context window; it tracks the context-overflow fallback.
func (s *searcher) find(accept func(table.Model) bool) (string, []string) {
	for tier := s.start; ; {
		all := candidates(s.in, tier, accept)
		for _, id := range all {
			window := s.in.Table.Models[id].ContextWindow
			if window > s.overflowWindow || (window == s.overflowWindow && window > 0 && (s.overflowModel == "" || id < s.overflowModel)) {
				s.overflowModel, s.overflowWindow = id, window
			}
		}
		fitting, filtered := filterContextCandidates(s.in, all)
		s.contextFiltered = s.contextFiltered || filtered
		if len(fitting) > 0 {
			return tier, fitting
		}
		next, ok := tierUp[tier]
		if !ok {
			return "", nil
		}
		tier = next
	}
}

func (s *searcher) reasonAt(tier string) string {
	if tier != s.start {
		return "tier-raised"
	}
	return "ranked"
}

// pick ranks the candidates of one tier: extraction takes the cheapest, other categories
// the best score on the first benchmark that scores any of them, else the cheapest.
func (s *searcher) pick(tier string, ids []string) Choice {
	reason := s.reasonAt(tier)
	if s.in.Category == "extraction" {
		return Choice{Model: cheapest(s.in.Table, ids), Tier: tier, Thinking: s.thinking, Reason: fallbackReason(reason)}
	}
	for _, benchmark := range BenchmarksFor(s.in.Category) {
		ranked := make([]scored, 0, len(ids))
		for _, id := range ids {
			model := s.in.Table.Models[id]
			score, ok := scoreAt(model.Scores[benchmark], s.thinking)
			if !ok {
				continue
			}
			ranked = append(ranked, scored{id: id, score: score, cost: model.Cost.Input + model.Cost.Output})
		}
		if len(ranked) == 0 {
			continue
		}
		winner := bestScored(ranked)
		return Choice{Model: winner.id, Tier: tier, Thinking: s.thinking, Benchmark: benchmark, Score: winner.score.Value, Reason: reason}
	}
	return Choice{Model: cheapest(s.in.Table, ids), Tier: tier, Thinking: s.thinking, Reason: fallbackReason(reason)}
}

// reserve serves from models without scores, only when no scored model is usable.
func (s *searcher) reserve(accept func(table.Model) bool) (Choice, bool) {
	tier, ids := s.find(accept)
	if len(ids) == 0 {
		return Choice{}, false
	}
	return Choice{Model: cheapest(s.in.Table, ids), Tier: tier, Thinking: s.thinking, Reason: fallbackReason(s.reasonAt(tier))}, true
}

// best is the highest score at the thinking level on one benchmark; ties go to the lower id.
func (s *searcher) best(ids []string, benchmark string) (scored, bool) {
	var top scored
	found := false
	for _, id := range ids {
		score, ok := scoreAt(s.in.Table.Models[id].Scores[benchmark], s.thinking)
		if !ok {
			continue
		}
		if !found || score.Value > top.score.Value || (score.Value == top.score.Value && id < top.id) {
			top, found = scored{id: id, score: score}, true
		}
	}
	return top, found
}

// openBeats looks for an open model that leads the best subscription found in subTier by
// the policy's gap, on the first benchmark both sides were measured on with a known
// scale, and by more than their margins together. Open models are considered from the
// start tier up to subTier. With no such comparison the subscription stays.
func (s *searcher) openBeats(subTier string, subIDs []string) (Choice, bool) {
	p := s.in.Policy
	if !p.openEnabled() {
		return Choice{}, false
	}
	var openIDs []string
	for tier := s.start; ; {
		fitting, _ := filterContextCandidates(s.in, candidates(s.in, tier, func(m table.Model) bool {
			r, _ := p.route(m)
			return r == RouteOpen && hasScores(m)
		}))
		openIDs = append(openIDs, fitting...)
		if tier == subTier {
			break
		}
		tier = tierUp[tier]
	}
	sort.Strings(openIDs)
	for _, benchmark := range BenchmarksFor(s.in.Category) {
		gap, comparable := p.minGap(s.in.Table.Benchmarks[benchmark].Unit)
		sub, haveSub := s.best(subIDs, benchmark)
		open, haveOpen := s.best(openIDs, benchmark)
		if !comparable || !haveSub || !haveOpen {
			continue
		}
		lead := open.score.Value - sub.score.Value
		if lead >= gap && lead > sub.score.Margin+open.score.Margin {
			tier := s.in.Table.Models[open.id].Tier
			return Choice{Model: open.id, Tier: tier, Thinking: s.thinking, Benchmark: benchmark, Score: open.score.Value, Reason: s.reasonAt(tier)}, true
		}
		return Choice{}, false
	}
	return Choice{}, false
}
