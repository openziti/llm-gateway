package harness

import "time"

type State struct {
	GraceS  float64 `dd:"grace_s"`
	GPUs    []GPU   `dd:"gpus"`
	Engines []Engine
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
