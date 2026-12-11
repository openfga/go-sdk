package client

import (
	_context "context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	_nethttp "net/http"
	"regexp"
	"strconv"

	"github.com/openfga/language/pkg/go/utils/equivalentchecks"

	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/internal/constants"
	"github.com/openfga/go-sdk/internal/tokenfailure"
	"github.com/openfga/go-sdk/oauth2"
	"github.com/openfga/go-sdk/telemetry"
)

// The rule the server applies to BatchCheckItem.correlation_id:
// https://github.com/openfga/api/blob/c0650ce2169bcb39a72d73841fb531c200e32248/openfga/v1/openfga_service.proto#L1447
// In Go, \w and \d are ASCII only and $ matches only at the end of the text.
var correlationIdPattern = regexp.MustCompile(`^[\w\d-]{1,36}$`)

// modelReadRetryParams reads the model once: a failed read either fails the call or sends
// the checks unmerged right away. MinWaitInMs is unused, but must be valid.
var modelReadRetryParams = fgaSdk.RetryParams{MaxRetry: 0, MinWaitInMs: constants.DefaultMinWaitInMs}

func mergeEquivalentChecksEnabled(options *BatchCheckOptions) bool {
	return options.MergeEquivalentChecks != nil && *options.MergeEquivalentChecks
}

// mergedBatchCheck runs a BatchCheck call with MergeEquivalentChecks on. The store and model
// are fixed for the whole call, so the model read and every chunk use the same ones.
func (client *OpenFgaClient) mergedBatchCheck(ctx _context.Context, storeId string, authorizationModelId string, checks []ClientBatchCheckItem, options *BatchCheckOptions) (*fgaSdk.BatchCheckResponse, error) {
	if storeId == "" {
		return nil, FgaRequiredParamError{param: "StoreId"}
	}
	if authorizationModelId == "" {
		return nil, FgaRequiredParamError{
			param: "AuthorizationModelId",
			error: "AuthorizationModelId is required when MergeEquivalentChecks is on",
		}
	}
	if err := validateCorrelationIds(checks); err != nil {
		return nil, err
	}

	key := modelCacheKey{storeId: storeId, authorizationModelId: authorizationModelId}
	metrics := client.newMergeMetrics(key)
	groups, err := client.groupEquivalentChecks(ctx, key, checks, options.Headers, metrics)
	if err != nil {
		return nil, err
	}

	results, answered, err := client.sendBatchChecks(ctx, storeId, &authorizationModelId, checksToSend(checks, groups), options)
	// Only the checks the FGA API answered count as sent, also when another request failed.
	metrics.checksSent(ctx, answered)
	if err != nil {
		return nil, err
	}

	return newBatchCheckResponse(expandResults(checks, groups, results)), nil
}

// validateCorrelationIds returns an error if a check's correlation ID is missing, invalid
// or used twice. The server would reject these too, and merging could hide them.
func validateCorrelationIds(checks []ClientBatchCheckItem) error {
	seen := make(map[string]struct{}, len(checks))

	for i := range checks {
		id := checks[i].CorrelationId

		if id == "" {
			return FgaInvalidError{
				param: "CorrelationId",
				error: fmt.Sprintf("CorrelationId is required: it must match %s", correlationIdPattern),
			}
		}
		if !correlationIdPattern.MatchString(id) {
			return FgaInvalidError{
				param: "CorrelationId",
				error: fmt.Sprintf("CorrelationId (%s) is invalid: it must match %s", id, correlationIdPattern),
			}
		}
		if _, ok := seen[id]; ok {
			return FgaInvalidError{
				param: "CorrelationId",
				error: fmt.Sprintf("Duplicate CorrelationId (%s) provided", id),
			}
		}
		seen[id] = struct{}{}
	}

	return nil
}

// groupEquivalentChecks groups the checks using the model's aliases, or puts each check in a
// group of its own if the model can't be read or the checks can't be grouped. It returns an
// error if the model read fails in a way that fails the call, or if ctx ends first.
func (client *OpenFgaClient) groupEquivalentChecks(ctx _context.Context, key modelCacheKey, checks []ClientBatchCheckItem, headers map[string]string, metrics mergeMetrics) ([]equivalentchecks.Group, error) {

	// Calls that overlap share one read, sent with the headers of the call that started it.
	// The read can outlive this call, so it gets its own copy of the headers.
	headers = maps.Clone(headers)
	aliases, hit, err := client.modelCache.lookup(ctx, key, func(readCtx _context.Context) (*equivalentchecks.Aliases, error) {
		return client.loadModelAliases(readCtx, key, headers)
	})
	metrics.modelCacheLookup(ctx, hit)

	var groups []equivalentchecks.Group
	switch {
	case ctx.Err() != nil:
		// Nothing will be sent, so nothing is counted, even with a cached model.
		return nil, ctx.Err()
	case err == nil:
		groups, err = resolveChecks(aliases, checks)
		if err != nil {
			slog.WarnContext(ctx, "merge_equivalent_checks: couldn't group the checks. Sending checks unmerged.",
				"store_id", key.storeId, "authorization_model_id", key.authorizationModelId, "error", err)
			groups = unmergedGroups(checks)
			metrics.fallback(ctx, 0)
		}
	case modelReadFailsCall(err):
		return nil, readError(err)
	default:
		if errors.Is(err, errReadCancelled) {
			// Nobody was waiting when the read failed, so it didn't warn.
			slog.WarnContext(ctx, "merge_equivalent_checks: the authorization model read this call waited for was cancelled. Sending checks unmerged.",
				"store_id", key.storeId, "authorization_model_id", key.authorizationModelId)
		}
		groups = unmergedGroups(checks)
		metrics.fallback(ctx, responseStatusCode(err))
	}

	// Counted before sending. The checks sent are counted once the FGA API answers them.
	metrics.checksRequested(ctx, len(checks))
	return groups, nil
}

// loadModelAliases reads the model and works out its aliases. It runs once per shared read,
// so it warns here, once per failed read, when the checks will be sent unmerged.
func (client *OpenFgaClient) loadModelAliases(ctx _context.Context, key modelCacheKey, headers map[string]string) (*equivalentchecks.Aliases, error) {
	aliases, err := client.readModelAliases(ctx, key, headers)
	// A read that failed because it was cancelled doesn't warn: the calls that came in since
	// get errReadCancelled, and warn themselves. One that failed on its own warns even if
	// every call left, since the calls that came in since get its error.
	if err != nil && !failedByCancel(ctx, err) && !modelReadFailsCall(err) {
		attrs := []any{"store_id", key.storeId, "authorization_model_id", key.authorizationModelId}
		if status := responseStatusCode(err); status != 0 {
			attrs = append(attrs, "status", status)
		}
		slog.WarnContext(ctx, "merge_equivalent_checks: couldn't read the authorization model. Sending checks unmerged.",
			append(attrs, "error", err)...)
	}
	return aliases, err
}

// readModelAliases reads the model with the call's headers, without retrying the read. The
// token request, if any, keeps the client's retry settings.
func (client *OpenFgaClient) readModelAliases(ctx _context.Context, key modelCacheKey, headers map[string]string) (*equivalentchecks.Aliases, error) {
	request := fgaSdk.NewAPIExecutorRequestBuilder("ReadAuthorizationModel", _nethttp.MethodGet, "/stores/{store_id}/authorization-models/{id}").
		WithPathParameter("store_id", key.storeId).
		WithPathParameter("id", key.authorizationModelId).
		WithHeaders(headers).
		WithRetryParams(&modelReadRetryParams).
		Build()

	// Only this read records token failures in tokenFailure. The token request itself uses
	// the credentials' context, so it isn't marked.
	ctx, tokenFailure := tokenfailure.WithMarker(ctx)
	var response fgaSdk.ReadAuthorizationModelResponse
	executorResponse, err := client.GetAPIExecutor().ExecuteWithDecode(ctx, request, &response)
	if err != nil {
		if tokenFailure.Marked() {
			return nil, readFailure{err: err, tokenFailed: true}
		}
		if failedByCancel(ctx, err) && isAuthFailure(executorResponse) {
			// The cancellation cut the body short, but the status already says these
			// credentials can't read the model. The calls waiting for the read now didn't
			// cancel it, so they get the auth error the status gives, not a context error.
			return nil, fgaSdk.NewFgaApiAuthenticationError(request.OperationName, nil, executorResponse.HTTPResponse, executorResponse.Body, key.storeId)
		}
		// A response the cancellation cut short with another error status keeps its status,
		// like one whose body can't be read. Without one, the read failed because it was
		// cancelled.
		return nil, withResponseStatus(executorResponse, err)
	}
	return newModelAliases(response.AuthorizationModel)
}

// readFailure is a failed model read, with what its error alone can't tell:
//   - tokenFailed: the SDK couldn't get an access token for it. When the http.Client's
//     Timeout fires, the client hides the *oauth2.TokenError, so the read finds out with a
//     tokenfailure.Marker instead.
//   - status: the response's error status, when the response body couldn't be read and the
//     executor returned a raw I/O error instead of an API error.
//
// The call fails with err, as it would with the option off: readError takes it out, so a
// readFailure never leaves the merge path and has no Unwrap.
type readFailure struct {
	err         error
	tokenFailed bool
	status      int
}

func (e readFailure) Error() string {
	return e.err.Error()
}

func (e readFailure) ResponseStatusCode() int {
	return e.status
}

// withResponseStatus adds the response's error status to err, unless err already has one.
func withResponseStatus(response *fgaSdk.APIExecutorResponse, err error) error {
	if response == nil || response.StatusCode < _nethttp.StatusMultipleChoices || responseStatusCode(err) != 0 {
		return err
	}
	return readFailure{err: err, status: response.StatusCode}
}

// isAuthFailure reports whether a model read got a 401 or 403 response.
func isAuthFailure(response *fgaSdk.APIExecutorResponse) bool {
	return response != nil && (response.StatusCode == _nethttp.StatusUnauthorized || response.StatusCode == _nethttp.StatusForbidden)
}

// readError returns the error a call fails with: the read's own error.
func readError(err error) error {
	var failure readFailure
	if errors.As(err, &failure) {
		return failure.err
	}
	return err
}

// newModelAliases works out the aliases of a model from its JSON form.
func newModelAliases(model *fgaSdk.AuthorizationModel) (*equivalentchecks.Aliases, error) {
	if model == nil {
		return nil, errors.New("the authorization model response is empty")
	}
	modelJSON, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	return equivalentchecks.NewAliases(modelJSON)
}

// modelReadFailsCall reports whether a failed model read fails the call instead of sending
// the checks unmerged. Without a token, or if the store or model doesn't exist, BatchCheck
// would fail too. Falling back on a 401 or 403 would hide wrong credentials.
func modelReadFailsCall(err error) bool {
	var failure readFailure
	var tokenErr *oauth2.TokenError
	var authErr fgaSdk.FgaApiAuthenticationError
	var notFoundErr fgaSdk.FgaApiNotFoundError
	var validationErr fgaSdk.FgaApiValidationError

	switch {
	case errors.As(err, &failure):
		return failure.tokenFailed || failure.status == _nethttp.StatusUnauthorized || failure.status == _nethttp.StatusForbidden
	case errors.As(err, &tokenErr), errors.As(err, &authErr):
		return true
	case errors.As(err, &notFoundErr):
		return notFoundErr.ResponseCode() == fgaSdk.NOTFOUNDERRORCODE_STORE_ID_NOT_FOUND
	case errors.As(err, &validationErr):
		return validationErr.ResponseCode() == fgaSdk.ERRORCODE_AUTHORIZATION_MODEL_NOT_FOUND
	}
	return false
}

// responseStatusCode returns the HTTP status of an API error, or 0 if there's none.
func responseStatusCode(err error) int {
	var apiErr interface{ ResponseStatusCode() int }
	if errors.As(err, &apiErr) {
		return apiErr.ResponseStatusCode()
	}
	return 0
}

// resolveChecks groups the checks. A panic, or groups that don't hold every check exactly
// once, is returned as an error, so a bug in grouping can't break the call.
func resolveChecks(aliases *equivalentchecks.Aliases, checks []ClientBatchCheckItem) (groups []equivalentchecks.Group, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			groups, err = nil, fmt.Errorf("equivalentchecks.Resolve panicked: %v", recovered)
		}
	}()

	return checkedGroups(aliases.Resolve(toEquivalentChecks(checks)), len(checks))
}

// checkedGroups returns groups if they hold each of the checks exactly once, or an error.
func checkedGroups(groups []equivalentchecks.Group, checks int) ([]equivalentchecks.Group, error) {
	seen := make([]bool, checks)
	count := 0
	for _, group := range groups {
		if len(group.Members) == 0 {
			return nil, errors.New("equivalentchecks.Resolve returned an empty group")
		}
		for _, member := range group.Members {
			if member < 0 || member >= checks || seen[member] {
				return nil, fmt.Errorf("equivalentchecks.Resolve returned check %d in the wrong place", member)
			}
			seen[member] = true
			count++
		}
	}
	if count != checks {
		return nil, fmt.Errorf("equivalentchecks.Resolve grouped %d of %d checks", count, checks)
	}
	return groups, nil
}

// toEquivalentChecks converts the checks for Resolve. Values are passed through as they are,
// so nil and empty contextual tuples stay apart.
func toEquivalentChecks(checks []ClientBatchCheckItem) []equivalentchecks.Check {
	converted := make([]equivalentchecks.Check, len(checks))
	for i := range checks {
		check := &checks[i]
		converted[i] = equivalentchecks.Check{
			CorrelationID:    check.CorrelationId,
			User:             check.User,
			Relation:         check.Relation,
			Object:           check.Object,
			Context:          mapValue(check.Context),
			ContextualTuples: toEquivalentTuples(check.ContextualTuples),
		}
	}
	return converted
}

func toEquivalentTuples(tuples []ClientContextualTupleKey) []equivalentchecks.Tuple {
	if tuples == nil {
		return nil
	}
	converted := make([]equivalentchecks.Tuple, len(tuples))
	for i := range tuples {
		tuple := &tuples[i]
		converted[i] = equivalentchecks.Tuple{User: tuple.User, Relation: tuple.Relation, Object: tuple.Object}
		if tuple.Condition != nil {
			converted[i].Condition = &equivalentchecks.Condition{
				Name:    tuple.Condition.Name,
				Context: mapValue(tuple.Condition.Context),
			}
		}
	}
	return converted
}

// mapValue returns the map a context points to, or nil for no context.
func mapValue(context *map[string]interface{}) map[string]interface{} {
	if context == nil {
		return nil
	}
	return *context
}

// unmergedGroups puts each check in a group of its own, sent as is.
func unmergedGroups(checks []ClientBatchCheckItem) []equivalentchecks.Group {
	groups := make([]equivalentchecks.Group, len(checks))
	for i := range checks {
		groups[i] = equivalentchecks.Group{
			CorrelationID: checks[i].CorrelationId,
			Relation:      checks[i].Relation,
			Members:       []int{i},
			AsIs:          true,
		}
	}
	return groups
}

// checksToSend returns one check per group: its first check, with the group's relation and
// correlation ID. Context and contextual tuples are the first check's own values. For a
// check sent as is, the relation and ID are the caller's.
func checksToSend(checks []ClientBatchCheckItem, groups []equivalentchecks.Group) []ClientBatchCheckItem {
	sent := make([]ClientBatchCheckItem, len(groups))
	for i, group := range groups {
		sent[i] = checks[group.Members[0]]
		sent[i].Relation = group.Relation
		sent[i].CorrelationId = group.CorrelationID
	}
	return sent
}

// expandResults copies each group's result to every check in it, keyed by the check's
// correlation ID. A group without a result gives each of its checks an error, never "not
// allowed". Results for unknown correlation IDs are ignored.
func expandResults(checks []ClientBatchCheckItem, groups []equivalentchecks.Group, results map[string]fgaSdk.BatchCheckSingleResult) map[string]fgaSdk.BatchCheckSingleResult {
	expanded := make(map[string]fgaSdk.BatchCheckSingleResult, len(checks))
	for _, group := range groups {
		result, ok := results[group.CorrelationID]
		if !ok {
			message := fmt.Sprintf("No result returned for correlation_id (%s)", group.CorrelationID)
			result = fgaSdk.BatchCheckSingleResult{Error: &fgaSdk.CheckError{Message: &message}}
		}
		for _, member := range group.Members {
			expanded[checks[member].CorrelationId] = copyResult(result)
		}
	}
	return expanded
}

// copyResult gives each check its own result, so changing one check's result doesn't
// change the others in its group.
func copyResult(result fgaSdk.BatchCheckSingleResult) fgaSdk.BatchCheckSingleResult {
	copied := fgaSdk.BatchCheckSingleResult{Allowed: copyPointer(result.Allowed)}
	if result.Error != nil {
		copied.Error = &fgaSdk.CheckError{
			InputError:    copyPointer(result.Error.InputError),
			InternalError: copyPointer(result.Error.InternalError),
			Message:       copyPointer(result.Error.Message),
		}
	}
	return copied
}

func copyPointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// mergeMetrics records the metrics of one BatchCheck call with MergeEquivalentChecks on.
// They're only recorded with the SDK's own telemetry.Metrics.
type mergeMetrics struct {
	metrics *telemetry.Metrics
	key     modelCacheKey
}

func (client *OpenFgaClient) newMergeMetrics(key modelCacheKey) mergeMetrics {
	var configuration *telemetry.Configuration
	if config := client.GetConfig(); config != nil {
		configuration = config.Telemetry
	}
	metrics, _ := telemetry.GetMetrics(telemetry.TelemetryFactoryParameters{Configuration: configuration}).(*telemetry.Metrics)
	return mergeMetrics{metrics: metrics, key: key}
}

func (m mergeMetrics) attributes() map[*telemetry.Attribute]string {
	return map[*telemetry.Attribute]string{
		telemetry.FGAClientRequestStoreID: m.key.storeId,
		telemetry.FGAClientRequestModelID: m.key.authorizationModelId,
	}
}

func (m mergeMetrics) modelCacheLookup(ctx _context.Context, hit bool) {
	if m.metrics == nil {
		return
	}
	attrs := m.attributes()
	attrs[telemetry.FGAClientModelCacheResult] = "miss"
	if hit {
		attrs[telemetry.FGAClientModelCacheResult] = "hit"
	}
	_, _ = m.metrics.ModelCacheLookup(ctx, 1, attrs)
}

// fallback records a call that fell back to sending its checks unmerged. status is the
// failed read's HTTP status, or 0.
func (m mergeMetrics) fallback(ctx _context.Context, status int) {
	if m.metrics == nil {
		return
	}
	attrs := m.attributes()
	if status != 0 {
		attrs[telemetry.HTTPResponseStatusCode] = strconv.Itoa(status)
	}
	_, _ = m.metrics.BatchCheckMergeFallback(ctx, 1, attrs)
}

func (m mergeMetrics) checksRequested(ctx _context.Context, requested int) {
	if m.metrics == nil {
		return
	}
	_, _ = m.metrics.BatchCheckChecksRequested(ctx, int64(requested), m.attributes())
}

// checksSent records the checks in requests the FGA API answered, with results or an error.
// A call none of whose requests got an answer records nothing.
func (m mergeMetrics) checksSent(ctx _context.Context, answered int) {
	if m.metrics == nil || answered == 0 {
		return
	}
	_, _ = m.metrics.BatchCheckChecksSent(ctx, int64(answered), m.attributes())
}
