package client

import (
	"errors"
	"slices"

	fgaSdk "github.com/openfga/go-sdk"
)

// FgaRequiredParamError Provides access to the body, error and model on returned errors.
type FgaRequiredParamError struct {
	error string
	param string
}

// Error returns non-empty string if there was an error.
func (e FgaRequiredParamError) Error() string {
	if e.error == "" {
		return "Required parameter " + e.Param() + " was not provided"
	}
	return e.error
}

// Param returns the name of the missing parameter
func (e FgaRequiredParamError) Param() string {
	return e.param
}

// FgaInvalidError Provides access to the body, error and model on returned errors.
type FgaInvalidError struct {
	error       string
	param       string
	description string
}

// Error returns non-empty string if there was an error.
func (e FgaInvalidError) Error() string {
	if e.error == "" {
		return "Parameter " + e.Param() + " is not a valid " + e.description
	}
	return e.error
}

// Param returns the name of the invalid parameter
func (e FgaInvalidError) Param() string {
	return e.param
}

// FgaMergeEquivalentChecksError is why BatchCheck with MergeEquivalentChecks on couldn't merge
// the checks, for example a model it couldn't use. The checks are sent unmerged.
type FgaMergeEquivalentChecksError struct {
	error string
	cause error
}

// Error returns the error's message, then its cause's if it has one.
func (e FgaMergeEquivalentChecksError) Error() string {
	if e.cause == nil {
		return e.error
	}
	return e.error + ": " + e.cause.Error()
}

// Unwrap returns the error that caused it, or nil.
func (e FgaMergeEquivalentChecksError) Unwrap() error {
	return e.cause
}

// failedCall wraps an error that fails the call, which returns it as it would with
// MergeEquivalentChecks off instead of sending the checks unmerged.
type failedCall struct {
	err error
}

func (e failedCall) Error() string {
	return e.err.Error()
}

func (e failedCall) Unwrap() error {
	return e.err
}

// noToken wraps the error of a request that couldn't get an access token.
type noToken struct {
	err error
}

func (e noToken) Error() string {
	return e.err.Error()
}

// noAccess wraps the error of a request that got a 401 or 403. It keeps the status, since
// err may not have it if the response's body couldn't be read.
type noAccess struct {
	err    error
	status int
}

func (e noAccess) Error() string {
	return e.err.Error()
}

func (e noAccess) Unwrap() error {
	return e.err
}

// ResponseStatusCode returns the response's HTTP status.
func (e noAccess) ResponseStatusCode() int {
	return e.status
}

// isFgaApiError reports whether a request failed with one of the HTTP statuses, or with an FGA
// API error whose code is one of codes. The response gives the status even if its body wasn't read.
func isFgaApiError(response *fgaSdk.APIExecutorResponse, err error, statuses []int, codes []string) bool {
	if response != nil && slices.Contains(statuses, response.StatusCode) {
		return true
	}
	code := fgaApiErrorCode(err)
	return code != "" && slices.Contains(codes, code)
}

// fgaApiErrorCode returns the code of an FGA API error, like "store_id_not_found", or "".
func fgaApiErrorCode(err error) string {
	var validationErr fgaSdk.FgaApiValidationError
	var notFoundErr fgaSdk.FgaApiNotFoundError
	var internalErr fgaSdk.FgaApiInternalError
	var otherErr interface{ ResponseCode() string }
	switch {
	case errors.As(err, &validationErr):
		return string(validationErr.ResponseCode())
	case errors.As(err, &notFoundErr):
		return string(notFoundErr.ResponseCode())
	case errors.As(err, &internalErr):
		return string(internalErr.ResponseCode())
	case errors.As(err, &otherErr):
		return otherErr.ResponseCode()
	}
	return ""
}

// responseStatusCode returns the HTTP status of an API error, or 0 if there's none.
func responseStatusCode(err error) int {
	var apiErr interface{ ResponseStatusCode() int }
	if errors.As(err, &apiErr) {
		return apiErr.ResponseStatusCode()
	}
	return 0
}
