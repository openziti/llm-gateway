package status

import "time"

// Snapshot is the hub in the present tense.
type Snapshot struct {
	Version   string
	Boot      string // the request feed's boot id; it changes when the hub restarts
	StartedAt time.Time
	UptimeS   float64 // so a reader need not trust its own clock
	InFlight  int64
	Endpoints []Endpoint
	Models    []Model
	Hosted    []Hosted
	Hosts     []Host `dd:"hosts,+omitempty"` // in config order; absent with no harness configured
}

// Endpoint is one local endpoint, in config order. one linked to an engine
// takes the engine's state, unless that is "unknown", and is otherwise "healthy"
// or "unhealthy".
type Endpoint struct {
	Name         string
	State        string
	Engine       string     `dd:"engine,+omitempty"` // "<harness>/<engine>", when linked
	ProbedAt     *time.Time `dd:"probed_at,+omitempty"`
	ProbeS       *float64   `dd:"probe_s,+omitempty"`
	ModelsSource string     // "declared" or "discovered"
	Models       []string
	Mismatch     *Mismatch `dd:"mismatch,+omitempty"`
}

// Mismatch is a declared endpoint's disagreement with its own listing.
type Mismatch struct {
	Missing []string // declared ids the listing lacks
	Extra   []string // listed ids the declaration lacks
}

// Model is one model the catalog holds, servable or not.
type Model struct {
	ID       string
	Pool     []string // endpoint names
	Servable bool     // some member is healthy and in rotation
}

// Hosted is one configured hosted provider's model list.
type Hosted struct {
	Provider  string
	State     string     // "available" or "unavailable"
	FetchedAt *time.Time `dd:"fetched_at,+omitempty"`
	Models    int
}
