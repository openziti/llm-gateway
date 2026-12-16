package status

import "time"

// Host is one inference host, as its harness last described it. while the
// harness cannot be reached there are no GPUs or claims to show, and every
// engine's state is "unknown".
type Host struct {
	Name      string
	Reachable bool
	PolledAt  *time.Time `dd:"polled_at,+omitempty"` // when its harness last answered
	GraceS    *float64   `dd:"grace_s,+omitempty"`
	GPUs      []GPU      `dd:"gpus"`
	Engines   []Engine
	Claims    []Claim
}

// GPU is one GPU. its figures are absent when the host has none to report.
type GPU struct {
	Index          int
	UUID           string `dd:"uuid"`
	Name           string
	MemoryUsedMiB  *int64   `dd:"memory_used_mib,+omitempty"`
	MemoryTotalMiB *int64   `dd:"memory_total_mib,+omitempty"`
	OtherMiB       *int64   `dd:"other_mib,+omitempty"` // held by something other than the host's engines
	UtilizationPct *float64 `dd:"utilization_pct,+omitempty"`
}

// Engine is one engine: its harness's report of it joined with what the hub
// knows of its endpoints.
type Engine struct {
	Name       string
	GPUs       []int      `dd:"gpus"`
	State      string     // "ready", "loading", "unresponsive", "running", "draining", "stopped", "claimed", "failed", or "unknown"
	Since      *time.Time `dd:"since,+omitempty"`
	Endpoints  []string   // the local endpoints it stands behind
	LastChange *Change    `dd:"last_change,+omitempty"` // root only
}

// Change is the last start or stop the harness made of an engine.
type Change struct {
	When time.Time
	Verb string
	By   string
	Why  string
}

// Claim is one claimed GPU.
type Claim struct {
	GPU        int    `dd:"gpu"`
	State      string // "pending" or "held"
	Since      time.Time
	GraceUntil *time.Time `dd:"grace_until,+omitempty"`
	By         *string    `dd:"by,+omitempty"`   // root only
	Note       *string    `dd:"note,+omitempty"` // root only
	Stopped    []string   // engines that start when it is released
	Conflicts  []string   // engines running on the GPU while it is held
}
