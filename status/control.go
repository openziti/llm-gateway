package status

import "time"

// EngineRequest is the body of a start or a stop.
type EngineRequest struct {
	Why string
}

// ClaimRequest is the body of a claim. Grace is "host", the default, for the
// host's own grace, or "none".
type ClaimRequest struct {
	Note  string
	Grace string
}

// ActionLog is the control actions the hub holds, oldest first. it has only
// what went through the hub, and is lost when the hub restarts.
type ActionLog struct {
	Actions []Action
}

// Action is one control action. Error says why a failed one failed.
type Action struct {
	At      time.Time // when it was asked for
	By      string    // the root key's name
	Verb    string    // "start", "stop", "claim", or "release"
	Target  string    // "<harness>/<engine>" or "<harness>/<gpu index>"
	Why     string    // the reason given, or a claim's note
	Outcome string    // "pending" until it ends, then "ok" or "failed"
	Error   string    `dd:"error,+omitempty"`
}
