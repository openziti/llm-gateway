package providers

import "fmt"

// UnavailableError is the hub's own answer for a model the catalog holds that
// no endpoint could serve. it never names an endpoint: a consumer has no need
// for the lab's host names.
type UnavailableError struct {
	Model  string
	Reason string
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("model '%s' is unavailable: %s", e.Model, e.Reason)
}

// APIError renders the refusal as the 503 a client receives.
func (e *UnavailableError) APIError() *APIError {
	return NewAPIError(e.Error(), ErrorTypeServiceUnavailable)
}
