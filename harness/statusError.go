package harness

import (
	"fmt"

	"github.com/openziti/llm-gateway/providers"
)

// StatusError is a harness's own answer to a request it refused or failed.
type StatusError struct {
	Code int
	API  providers.APIError // no message when the answer carried no error envelope
}

func (e *StatusError) Error() string {
	if e.API.Message == "" {
		return fmt.Sprintf("harness answered HTTP %d", e.Code)
	}
	return fmt.Sprintf("harness answered HTTP %d: %s", e.Code, e.API.Message)
}
