package client

import (
	"fmt"
	"regexp"
)

// The rule the server applies to BatchCheckItem.correlation_id:
// https://github.com/openfga/api/blob/c0650ce2169bcb39a72d73841fb531c200e32248/openfga/v1/openfga_service.proto#L1447
// In Go, \w and \d are ASCII only and $ matches only at the end of the text.
var correlationIdPattern = regexp.MustCompile(`^[\w\d-]{1,36}$`)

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
