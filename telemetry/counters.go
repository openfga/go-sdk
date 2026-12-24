package telemetry

const (
	METRIC_COUNTER_CREDENTIALS_REQUEST string = "fga-client.credentials.request"
	METRIC_COUNTER_REQUEST_COUNT       string = "fga-client.request.count"

	METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED string = "fga-client.batch_check.checks_requested"
	METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT      string = "fga-client.batch_check.checks_sent"
	METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK   string = "fga-client.batch_check.merge_fallback"
	METRIC_COUNTER_MODEL_CACHE_LOOKUP           string = "fga-client.model_cache.lookup"
)

var CredentialsRequest = &Counter{
	Name:        METRIC_COUNTER_CREDENTIALS_REQUEST,
	Description: "The total number of times new access tokens have been requested using ClientCredentials.",
}

var RequestCount = &Counter{
	Name:        METRIC_COUNTER_REQUEST_COUNT,
	Description: "The total number of HTTP requests made by the SDK.",
}

var BatchCheckChecksRequested = &Counter{
	Name:        METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED,
	Description: "The total number of checks passed to BatchCheck with MergeEquivalentChecks on, in calls that go on to send them. A call that fails before sending, for example because the model doesn't exist, isn't counted.",
}

var BatchCheckChecksSent = &Counter{
	Name:        METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT,
	Description: "The total number of checks sent by BatchCheck with MergeEquivalentChecks on, counted for each request whose last attempt got an HTTP response from the FGA API, with results or an error. A request whose last attempt got no response, like one that failed with a network error, isn't counted.",
}

var BatchCheckMergeFallback = &Counter{
	Name:        METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK,
	Description: "The total number of BatchCheck calls with MergeEquivalentChecks on that fell back to sending their checks unmerged, because the authorization model read failed with an error that doesn't fail the call (such as a 401, a 403, a 429, a 5xx or a timeout), a recent read failed that way, a read another call started failed in a way that fails only that call (a missing store or model), or the checks couldn't be grouped. A call whose model read, or a recent one, couldn't get an access token isn't counted.",
}

var ModelCacheLookup = &Counter{
	Name:        METRIC_COUNTER_MODEL_CACHE_LOOKUP,
	Description: "The total number of authorization model cache lookups by BatchCheck with MergeEquivalentChecks on.",
}
