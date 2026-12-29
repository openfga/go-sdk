package client

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fgaSdk "github.com/openfga/go-sdk"
)

// The shared cases are copied from openfga/language. Run `make update-equivalent-checks-cases`
// to update them.
const equivalentChecksCasesFile = "testdata/equivalent-checks-cases.json"

type equivalentChecksCase struct {
	Name         string          `json:"name"`
	Model        json.RawMessage `json:"model"`
	Checks       []caseCheck     `json:"checks"`
	ExpectedSent []caseSentCheck `json:"expected_sent"`
}

type caseCheck struct {
	ID               string                  `json:"id"`
	User             string                  `json:"user"`
	Relation         string                  `json:"relation"`
	Object           string                  `json:"object"`
	Context          *map[string]interface{} `json:"context,omitempty"`
	ContextualTuples []caseTuple             `json:"contextual_tuples,omitempty"`
}

type caseTuple struct {
	User      string         `json:"user"`
	Relation  string         `json:"relation"`
	Object    string         `json:"object"`
	Condition *caseCondition `json:"condition,omitempty"`
}

type caseCondition struct {
	Name    string                  `json:"name"`
	Context *map[string]interface{} `json:"context,omitempty"`
}

type caseSentCheck struct {
	caseCheck
	For []string `json:"for"`
}

// decodeCaseJSON keeps numbers as written (json.Number), so 1 and 1.0 reach Resolve as
// different values, the way a caller could pass them.
func decodeCaseJSON(t *testing.T, data []byte, value any) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(value))
}

func loadEquivalentChecksCases(t *testing.T) []equivalentChecksCase {
	t.Helper()
	data, err := os.ReadFile(equivalentChecksCasesFile)
	require.NoError(t, err)

	var file struct {
		Cases []json.RawMessage `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(data, &file))
	require.NotEmpty(t, file.Cases)

	cases := make([]equivalentChecksCase, len(file.Cases))
	for i, raw := range file.Cases {
		decodeCaseJSON(t, raw, &cases[i])
	}
	return cases
}

// toClientCheck builds the SDK's own check type from a case. Contextual tuples keep the
// difference between absent (nil) and an empty list.
func toClientCheck(check caseCheck) ClientBatchCheckItem {
	item := ClientBatchCheckItem{
		User:          check.User,
		Relation:      check.Relation,
		Object:        check.Object,
		CorrelationId: check.ID,
		Context:       check.Context,
	}
	if check.ContextualTuples != nil {
		item.ContextualTuples = make([]ClientContextualTupleKey, 0, len(check.ContextualTuples))
	}
	for _, tuple := range check.ContextualTuples {
		key := ClientContextualTupleKey{User: tuple.User, Relation: tuple.Relation, Object: tuple.Object}
		if tuple.Condition != nil {
			key.Condition = &fgaSdk.RelationshipCondition{Name: tuple.Condition.Name, Context: tuple.Condition.Context}
		}
		item.ContextualTuples = append(item.ContextualTuples, key)
	}
	return item
}

func toCaseSentCheck(sent ClientBatchCheckItem, members []string) caseSentCheck {
	check := caseSentCheck{
		caseCheck: caseCheck{
			ID:       sent.CorrelationId,
			User:     sent.User,
			Relation: sent.Relation,
			Object:   sent.Object,
			Context:  sent.Context,
		},
		For: members,
	}
	if sent.ContextualTuples != nil {
		check.ContextualTuples = make([]caseTuple, 0, len(sent.ContextualTuples))
	}
	for _, tuple := range sent.ContextualTuples {
		converted := caseTuple{User: tuple.User, Relation: tuple.Relation, Object: tuple.Object}
		if tuple.Condition != nil {
			converted.Condition = &caseCondition{Name: tuple.Condition.Name, Context: tuple.Condition.Context}
		}
		check.ContextualTuples = append(check.ContextualTuples, converted)
	}
	return check
}

func TestEquivalentChecksSharedCases(t *testing.T) {
	t.Parallel()

	for _, testCase := range loadEquivalentChecksCases(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			t.Parallel()

			// The model goes through the SDK's own type, as it does after a read.
			var model fgaSdk.AuthorizationModel
			require.NoError(t, json.Unmarshal(testCase.Model, &model))
			aliases, err := newModelAliases(&model)
			require.NoError(t, err)

			checks := make([]ClientBatchCheckItem, len(testCase.Checks))
			for j, check := range testCase.Checks {
				checks[j] = toClientCheck(check)
			}
			// Grouped and sent from the snapshot, as BatchCheck does.
			checks, err = snapshotChecks(checks)
			require.NoError(t, err)

			groups, err := resolveChecks(aliases, checks)
			require.NoError(t, err)
			sent := checksToSend(checks, groups)

			actual := make([]caseSentCheck, len(sent))
			for j, group := range groups {
				members := make([]string, len(group.Members))
				for k, member := range group.Members {
					members[k] = checks[member].CorrelationId
				}
				actual[j] = toCaseSentCheck(sent[j], members)
			}
			assert.Equal(t, testCase.ExpectedSent, actual)

			// Equal values aren't enough (1 and 1.0 decode alike elsewhere), so check that
			// each sent check carries the first member's own context and contextual tuples.
			for j, group := range groups {
				first := checks[group.Members[0]]
				if first.Context == nil {
					assert.Nil(t, sent[j].Context)
				} else {
					assert.Same(t, first.Context, sent[j].Context, "context of %s", sent[j].CorrelationId)
				}
				assert.Equal(t, first.ContextualTuples == nil, sent[j].ContextualTuples == nil)
				assert.Len(t, sent[j].ContextualTuples, len(first.ContextualTuples))
				if len(first.ContextualTuples) > 0 {
					assert.Same(t, &first.ContextualTuples[0], &sent[j].ContextualTuples[0], "contextual tuples of %s", sent[j].CorrelationId)
				}
			}
		})
	}
}
