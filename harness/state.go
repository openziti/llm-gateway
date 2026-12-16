package harness

import "time"

type State struct {
	GraceS  float64 `dd:"grace_s"`
	GPUs    []GPU   `dd:"gpus"`
	Engines []Engine
	Claims  []Claim
}

type GPU struct {
	Index          int
	UUID           string `dd:"uuid"`
	Name           string
	MemoryUsedMiB  *int64   `dd:"memory_used_mib,+omitempty"`
	MemoryTotalMiB *int64   `dd:"memory_total_mib,+omitempty"`
	OtherMiB       *int64   `dd:"other_mib,+omitempty"`
	UtilizationPct *float64 `dd:"utilization_pct,+omitempty"`
}

// Claimed is how the wire reports an engine on a claim's list that is not
// running, stopped or failed alike. no runner reports it.
const Claimed RunState = "claimed"

type Engine struct {
	Name       string
	GPUs       []int `dd:"gpus"`
	State      RunState
	Since      *time.Time `dd:"since,+omitempty"`
	LastChange *Change    `dd:"last_change,+omitempty"`
}

type EngineAction struct {
	By  string
	Why string
}

type Change struct {
	When time.Time
	Verb string
	EngineAction
}

type ClaimState string

const (
	ClaimPending ClaimState = "pending" // its engines are still being stopped
	ClaimHeld    ClaimState = "held"
)

type Claim struct {
	GPU        int `dd:"gpu"`
	State      ClaimState
	Since      time.Time
	GraceUntil *time.Time `dd:"grace_until,+omitempty"`
	By         string
	Note       string
	Stopped    []string // engines release will start: those this claim stopped, or tried to
	Conflicts  []string // engines running on the GPU while the claim is held
}

// the values of ClaimRequest.Grace. empty means the host's.
const (
	GraceHost = "host"
	GraceNone = "none"
)

type ClaimRequest struct {
	By    string
	Note  string
	Grace string
}

type IdleReport struct {
	EngineAction
	Engines []string
}
