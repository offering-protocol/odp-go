package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	odp "github.com/offering-protocol/odp-go"
)

func (client *ServiceClient) validateSelectors(ctx context.Context, inspection Inspection, search odp.OfferingSearchRequest, policy *refinementPolicy) error {
	if len(search.Filters) == 0 && len(search.Refinements) == 0 && search.Sort == "" {
		return nil
	}
	var collection *odp.Collection
	if search.CollectionID != "" && supports(inspection.Document, odp.OperationGetCollection) {
		data, err := client.getWithInspection(ctx, inspection, odp.OperationGetCollection, search.CollectionID, odp.RepresentationFull, client.fallbacks.Collection)
		if err != nil {
			return err
		}
		value, err := parseAgentCollection(data)
		if err != nil {
			return err
		}
		collection = &value
	}
	catalog, quarantinedSorts := client.searchCatalog(ctx, inspection.Document, collection)
	if err := ctx.Err(); err != nil {
		return err
	}
	policy.filters = catalog.Filters
	missingCollection := search.CollectionID != "" && collection == nil
	partialFilters, partialSorts := missingCollection, missingCollection
	for _, issue := range catalog.Issues {
		if issue.Err == nil {
			continue
		}
		switch issue.Kind {
		case CapabilityKindFilters:
			partialFilters = true
		case CapabilityKindSorts:
			partialSorts = true
		}
	}
	for i, expr := range search.Filters {
		definition, ok := catalog.Filters[expr.ID]
		path := fmt.Sprintf("/filters/%d", i)
		if !ok && !partialFilters {
			return invalidSelector(path+"/id", "unknown filter")
		}
		if ok && !slices.Contains(definition.Operators, expr.Operator) {
			return invalidSelector(path+"/operator", "operator is not advertised for this filter")
		}
		if !validExpression(expr, definition.Type) {
			return invalidSelector(path+"/value", "value does not match the filter type or operator")
		}
	}
	for i, id := range search.Refinements {
		definition, ok := catalog.Filters[id]
		if (ok && !definition.Refinable) || (!ok && !partialFilters) {
			return invalidSelector(fmt.Sprintf("/refinements/%d", i), "filter is unavailable or not refinable")
		}
	}
	if _, ok := catalog.Sorts[search.Sort]; search.Sort != "" && !ok && (!partialSorts || quarantinedSorts[search.Sort]) {
		return invalidSelector("/sort", "sort is unavailable")
	}
	return nil
}

func invalidSelector(path, message string) error {
	return &odp.ValidationError{DocumentType: "Offering search request", Issues: []odp.ValidationIssue{{Path: path, Keyword: "search-capabilities", Message: message, Params: map[string]any{}}}}
}

func validExpression(expr odp.FilterExpression, kind odp.FilterType) bool {
	switch expr.Operator {
	case odp.OperatorExists:
		return validScalar(expr.Value, odp.FilterBoolean)
	case odp.OperatorIn:
		var values []json.RawMessage
		if json.Unmarshal(expr.Value, &values) != nil || len(values) == 0 {
			return false
		}
		// JSON Schema already checks JSON equality. Decimal and date-time
		// strings can encode equal values with distinct spellings.
		seen := make(map[string]bool, len(values))
		for _, value := range values {
			if kind == odp.FilterDecimal || kind == odp.FilterDateTime {
				key, ok := comparisonKey(value, kind)
				if !ok || seen[key] {
					return false
				}
				seen[key] = true
			} else if !validScalar(value, kind) {
				return false
			}
		}
		return true
	default:
		return validScalar(expr.Value, kind)
	}
}

var decimalValue = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

// The request schema already limits each scalar to a string, number or Boolean.
func validScalar(value json.RawMessage, kind odp.FilterType) bool {
	switch kind {
	case "":
		return value[0] != '['
	case odp.FilterDecimal, odp.FilterDateTime:
		_, ok := comparisonKey(value, kind)
		return ok
	case odp.FilterBoolean:
		return value[0] == 't' || value[0] == 'f'
	case odp.FilterNumber, odp.FilterInteger:
		if value[0] != '-' && (value[0] < '0' || value[0] > '9') {
			return false
		}
		if kind == odp.FilterNumber {
			return true
		}
		number, ok := new(big.Rat).SetString(string(value))
		return ok && number.IsInt()
	}
	var text string
	if json.Unmarshal(value, &text) != nil {
		return false
	}
	switch kind {
	case odp.FilterString:
		return true
	case odp.FilterDate:
		_, err := time.Parse(time.DateOnly, text)
		return err == nil
	}
	return false
}

func comparisonKey(value json.RawMessage, kind odp.FilterType) (string, bool) {
	var text string
	if json.Unmarshal(value, &text) != nil {
		return "", false
	}
	if kind == odp.FilterDecimal {
		if !decimalValue.MatchString(text) {
			return "", false
		}
		if strings.Contains(text, ".") {
			text = strings.TrimSuffix(strings.TrimRight(text, "0"), ".")
		}
		if text == "-0" {
			text = "0"
		}
		return text, true
	}
	instant, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return "", false
	}
	// time.Parse truncates fractions beyond nanoseconds. Normalize the whole
	// second to UTC and compare the original fractional digits separately.
	var fraction string
	if i := strings.IndexAny(text, ".,"); i >= 0 {
		digits := text[i+1:]
		fraction = strings.TrimRight(digits[:strings.IndexAny(digits, "Z+-")], "0")
	}
	return instant.UTC().Format(time.RFC3339) + fraction, true
}
