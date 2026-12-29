package telemetry

type AttributeConfiguration struct {
	Enabled bool `json:"enabled,omitempty"`
}

type MetricConfiguration struct {
	ATTR_FGA_CLIENT_MODEL_CACHE_RESULT       *AttributeConfiguration `json:"fga_client_model_cache_result,omitempty"`
	ATTR_FGA_CLIENT_REQUEST_CLIENT_ID        *AttributeConfiguration `json:"fga_client_request_client_id,omitempty"`
	ATTR_FGA_CLIENT_REQUEST_METHOD           *AttributeConfiguration `json:"fga_client_request_method,omitempty"`
	ATTR_FGA_CLIENT_REQUEST_MODEL_ID         *AttributeConfiguration `json:"fga_client_request_model_id,omitempty"`
	ATTR_FGA_CLIENT_REQUEST_STORE_ID         *AttributeConfiguration `json:"fga_client_request_store_id,omitempty"`
	ATTR_FGA_CLIENT_REQUEST_BATCH_CHECK_SIZE *AttributeConfiguration `json:"fga_client_request_batch_check_size,omitempty"`
	ATTR_FGA_CLIENT_RESPONSE_MODEL_ID        *AttributeConfiguration `json:"fga_client_response_model_id,omitempty"`
	ATTR_FGA_CLIENT_USER                     *AttributeConfiguration `json:"fga_client_user,omitempty"`
	ATTR_HTTP_CLIENT_REQUEST_DURATION        *AttributeConfiguration `json:"http_client_request_duration,omitempty"`
	ATTR_HTTP_HOST                           *AttributeConfiguration `json:"http_host,omitempty"`
	ATTR_HTTP_REQUEST_METHOD                 *AttributeConfiguration `json:"http_request_method,omitempty"`
	ATTR_HTTP_REQUEST_RESEND_COUNT           *AttributeConfiguration `json:"http_request_resend_count,omitempty"`
	ATTR_HTTP_RESPONSE_STATUS_CODE           *AttributeConfiguration `json:"http_response_status_code,omitempty"`
	ATTR_HTTP_SERVER_REQUEST_DURATION        *AttributeConfiguration `json:"http_server_request_duration,omitempty"`
	ATTR_URL_SCHEME                          *AttributeConfiguration `json:"url_scheme,omitempty"`
	ATTR_URL_FULL                            *AttributeConfiguration `json:"url_full,omitempty"`
	ATTR_USER_AGENT_ORIGINAL                 *AttributeConfiguration `json:"user_agent_original,omitempty"`
}

type MetricsConfiguration struct {
	METRIC_COUNTER_CREDENTIALS_REQUEST     *MetricConfiguration `json:"fga_client_credentials_request,omitempty"`
	METRIC_COUNTER_REQUEST_COUNT           *MetricConfiguration `json:"fga_client_request_count,omitempty"`
	METRIC_HISTOGRAM_REQUEST_DURATION      *MetricConfiguration `json:"fga_client_request_duration,omitempty"`
	METRIC_HISTOGRAM_QUERY_DURATION        *MetricConfiguration `json:"fga_client_query_duration,omitempty"`
	METRIC_HISTOGRAM_HTTP_REQUEST_DURATION *MetricConfiguration `json:"fga_client_http_request_duration,omitempty"`

	METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED *MetricConfiguration `json:"fga_client_batch_check_checks_requested,omitempty"`
	METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT      *MetricConfiguration `json:"fga_client_batch_check_checks_sent,omitempty"`
	METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK   *MetricConfiguration `json:"fga_client_batch_check_merge_fallback,omitempty"`
	METRIC_COUNTER_MODEL_CACHE_LOOKUP           *MetricConfiguration `json:"fga_client_model_cache_lookup,omitempty"`
}

type Configuration struct {
	Metrics *MetricsConfiguration `json:"metrics,omitempty"`
}

func DefaultTelemetryConfiguration() *Configuration {
	return &Configuration{
		Metrics: &MetricsConfiguration{
			METRIC_COUNTER_CREDENTIALS_REQUEST: &MetricConfiguration{
				ATTR_FGA_CLIENT_REQUEST_CLIENT_ID:        &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_REQUEST_METHOD:                 &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_MODEL_ID:         &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_STORE_ID:         &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_BATCH_CHECK_SIZE: &AttributeConfiguration{Enabled: false},
				ATTR_FGA_CLIENT_RESPONSE_MODEL_ID:        &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_HOST:                           &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_REQUEST_RESEND_COUNT:           &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_RESPONSE_STATUS_CODE:           &AttributeConfiguration{Enabled: true},
				ATTR_URL_FULL:                            &AttributeConfiguration{Enabled: true},
				ATTR_URL_SCHEME:                          &AttributeConfiguration{Enabled: true},
				ATTR_USER_AGENT_ORIGINAL:                 &AttributeConfiguration{Enabled: true},
			},
			METRIC_COUNTER_REQUEST_COUNT: &MetricConfiguration{
				ATTR_FGA_CLIENT_REQUEST_CLIENT_ID:        &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_REQUEST_METHOD:                 &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_MODEL_ID:         &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_STORE_ID:         &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_BATCH_CHECK_SIZE: &AttributeConfiguration{Enabled: false},
				ATTR_FGA_CLIENT_RESPONSE_MODEL_ID:        &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_HOST:                           &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_REQUEST_RESEND_COUNT:           &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_RESPONSE_STATUS_CODE:           &AttributeConfiguration{Enabled: true},
				ATTR_URL_FULL:                            &AttributeConfiguration{Enabled: true},
				ATTR_URL_SCHEME:                          &AttributeConfiguration{Enabled: true},
				ATTR_USER_AGENT_ORIGINAL:                 &AttributeConfiguration{Enabled: true},
			},
			METRIC_HISTOGRAM_REQUEST_DURATION: &MetricConfiguration{
				ATTR_FGA_CLIENT_REQUEST_CLIENT_ID:        &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_REQUEST_METHOD:                 &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_MODEL_ID:         &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_STORE_ID:         &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_BATCH_CHECK_SIZE: &AttributeConfiguration{Enabled: false},
				ATTR_FGA_CLIENT_RESPONSE_MODEL_ID:        &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_HOST:                           &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_REQUEST_RESEND_COUNT:           &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_RESPONSE_STATUS_CODE:           &AttributeConfiguration{Enabled: true},
				ATTR_URL_FULL:                            &AttributeConfiguration{Enabled: true},
				ATTR_URL_SCHEME:                          &AttributeConfiguration{Enabled: true},
				ATTR_USER_AGENT_ORIGINAL:                 &AttributeConfiguration{Enabled: true},
			},
			METRIC_HISTOGRAM_QUERY_DURATION: &MetricConfiguration{
				ATTR_FGA_CLIENT_REQUEST_CLIENT_ID:        &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_REQUEST_METHOD:                 &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_MODEL_ID:         &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_STORE_ID:         &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_BATCH_CHECK_SIZE: &AttributeConfiguration{Enabled: false},
				ATTR_FGA_CLIENT_RESPONSE_MODEL_ID:        &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_HOST:                           &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_REQUEST_RESEND_COUNT:           &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_RESPONSE_STATUS_CODE:           &AttributeConfiguration{Enabled: true},
				ATTR_URL_FULL:                            &AttributeConfiguration{Enabled: true},
				ATTR_URL_SCHEME:                          &AttributeConfiguration{Enabled: true},
				ATTR_USER_AGENT_ORIGINAL:                 &AttributeConfiguration{Enabled: true},
			},
			METRIC_HISTOGRAM_HTTP_REQUEST_DURATION: nil,
			METRIC_COUNTER_BATCH_CHECK_CHECKS_REQUESTED: &MetricConfiguration{
				ATTR_FGA_CLIENT_REQUEST_MODEL_ID: &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_STORE_ID: &AttributeConfiguration{Enabled: true},
			},
			METRIC_COUNTER_BATCH_CHECK_CHECKS_SENT: &MetricConfiguration{
				ATTR_FGA_CLIENT_REQUEST_MODEL_ID: &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_STORE_ID: &AttributeConfiguration{Enabled: true},
			},
			METRIC_COUNTER_BATCH_CHECK_MERGE_FALLBACK: &MetricConfiguration{
				ATTR_FGA_CLIENT_REQUEST_MODEL_ID: &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_STORE_ID: &AttributeConfiguration{Enabled: true},
				ATTR_HTTP_RESPONSE_STATUS_CODE:   &AttributeConfiguration{Enabled: true},
			},
			METRIC_COUNTER_MODEL_CACHE_LOOKUP: &MetricConfiguration{
				ATTR_FGA_CLIENT_MODEL_CACHE_RESULT: &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_MODEL_ID:   &AttributeConfiguration{Enabled: true},
				ATTR_FGA_CLIENT_REQUEST_STORE_ID:   &AttributeConfiguration{Enabled: true},
			},
		},
	}
}
