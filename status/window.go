package status

import "time"

// Window is the hub's bounded history: an hour of one-minute buckets per
// local endpoint, per dispatched model, and per GPU, refusal counts by reason,
// and the most recent refusals and health transitions. nothing in it names a
// key.
type Window struct {
	BucketS   float64
	Endpoints []Series
	Models    []Series
	Refusals  []RefusalBucket
	Recent    []Refusal
	Health    []Transition
	GPUs      []GPUSeries `dd:"gpus,+omitempty"` // absent when no harness reported a figure in the hour
}

// GPUSeries is one GPU's buckets, named "<harness>/<index>", sorted by name in
// the window.
type GPUSeries struct {
	Name    string
	Buckets []GPUBucket // oldest first, only buckets inside the window
}

// GPUBucket is one minute of one GPU, sampled each time its harness answers.
type GPUBucket struct {
	Start          time.Time
	Samples        int
	UtilizationSum float64
	MemoryUsedSum  int64 // MiB
	OtherSum       int64 // MiB
}

// Series is one endpoint's or model's buckets, sorted by name in the window.
type Series struct {
	Name    string
	Buckets []Bucket // oldest first, only buckets inside the window
}

// Bucket is one minute of one series. sums sit beside counts so a reader can
// combine buckets; a zero count says nothing was measured.
type Bucket struct {
	Start            time.Time
	Requests         int
	Errors           int
	DurationSumS     float64
	TTFTCount        int
	TTFTSumS         float64
	TPSCount         int
	TPSSum           float64
	UsageCount       int // completions that reported usage; the token sums cover only these
	PromptTokens     int64
	CompletionTokens int64
}

// RefusalBucket is one minute of refusals, counted by reason.
type RefusalBucket struct {
	Start    time.Time
	ByReason map[string]int
}

// Refusal is one recent refusal.
type Refusal struct {
	At     time.Time
	Reason string // "not_found", "list_unavailable", or "unavailable"
	Model  string
}

// Transition is one recent flip of an endpoint's health.
type Transition struct {
	At       time.Time
	Endpoint string
	State    string // "healthy" or "unhealthy"
}
