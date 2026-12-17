package client

import "github.com/openziti/llm-gateway/status"

// State is where the client stands with its hub. it is always in exactly one.
type State string

const (
	NotSetUp          State = "not set up"
	NoZrokEnvironment State = "no zrok environment"
	ShareNotFound     State = "share not found"
	NotGranted        State = "not granted"
	Connecting        State = "connecting"
	HubUnreachable    State = "hub unreachable"
	KeyRefused        State = "key refused"
	Connected         State = "connected"
)

// reachesHub says whether the door can carry requests. a refused key is the
// client's own, and each request brings another.
func (s State) reachesHub() bool {
	return s == Connected || s == KeyRefused
}

// Status is the state with what is known about it.
type Status struct {
	State  State
	Detail string         // what went wrong, when something did
	Answer int            // the hub's status code, set only when the key is refused
	WhoAmI *status.WhoAmI // set only when connected
}
