package client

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
