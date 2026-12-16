package agent

import (
	"encoding/json"
	"math/big"
	"slices"

	odp "github.com/offering-protocol/odp-go"
)

type ResolvedRefinement struct {
	Definition odp.FilterDefinition
	Group      odp.RefinementGroup
}

type RefinementIssueKind string

const (
	RefinementIssueInvalidValue     RefinementIssueKind = "invalid_value"
	RefinementIssueDuplicateValue   RefinementIssueKind = "duplicate_value"
	RefinementIssueUnresolvedFilter RefinementIssueKind = "unresolved_filter"
	RefinementIssueUnrequestedGroup RefinementIssueKind = "unrequested_group"
	RefinementIssueDuplicateGroup   RefinementIssueKind = "duplicate_group"
)

type RefinementIssue struct {
	FilterID string
	Kind     RefinementIssueKind
}

type RefinementDetails struct {
	Resolved []ResolvedRefinement
	Issues   []RefinementIssue
}

type OfferingSearchDetails struct {
	Page        odp.OfferingPage[odp.Offering]
	Refinements RefinementDetails
}

type ServiceOfferingDetails struct {
	ServiceOfferingResult
	Details RefinementDetails
}

func (policy refinementPolicy) resolve(page *odp.OfferingPage[odp.Offering], data []byte) RefinementDetails {
	var details RefinementDetails
	groups := page.Refinements
	if len(groups) == 0 {
		return details
	}
	// The public wire model decodes numbers into float64. Compare original JSON
	// scalars so rounding cannot turn a fraction into an integer or merge buckets.
	var raw struct {
		Refinements []struct {
			Values []struct{ Value json.RawMessage }
		}
	}
	decodeErr := json.Unmarshal(data, &raw)
	page.Refinements = nil
	counts := map[string]int{}
	for _, g := range groups {
		counts[g.FilterID]++
	}
	for i, g := range groups {
		id := g.FilterID
		def, ok := policy.filters[id]
		var issue RefinementIssueKind
		switch {
		case counts[id] == 0:
			continue
		case counts[id] > 1:
			issue = RefinementIssueDuplicateGroup
		case !slices.Contains(policy.requested, id):
			issue = RefinementIssueUnrequestedGroup
		case !ok:
			issue = RefinementIssueUnresolvedFilter
		default:
			if decodeErr != nil || i >= len(raw.Refinements) || len(raw.Refinements[i].Values) != len(g.Values) {
				issue = RefinementIssueInvalidValue
				break
			}
			issue = validateBuckets(raw.Refinements[i].Values, def.Type)
		}
		counts[id] = 0
		if issue != "" {
			details.Issues = append(details.Issues, RefinementIssue{FilterID: id, Kind: issue})
			continue
		}
		page.Refinements = append(page.Refinements, g)
		details.Resolved = append(details.Resolved, ResolvedRefinement{Definition: def, Group: g})
	}
	return details
}

func validateBuckets(values []struct{ Value json.RawMessage }, kind odp.FilterType) RefinementIssueKind {
	seen := map[string]bool{}
	for _, bucket := range values {
		raw := bucket.Value
		if len(raw) == 0 || !validScalar(raw, kind) {
			return RefinementIssueInvalidValue
		}
		key := string(raw)
		switch kind {
		case odp.FilterString:
			if json.Unmarshal(raw, &key) != nil {
				return RefinementIssueInvalidValue
			}
		case odp.FilterDecimal, odp.FilterDateTime:
			key, _ = comparisonKey(raw, kind)
		case odp.FilterInteger, odp.FilterNumber:
			number, ok := new(big.Rat).SetString(key)
			if !ok {
				return RefinementIssueInvalidValue
			}
			key = number.RatString()
		}
		if seen[key] {
			return RefinementIssueDuplicateValue
		}
		seen[key] = true
	}
	return ""
}
