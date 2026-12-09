package status

import "time"

// RequestPage is one read of the request feed, oldest first. Next is the
// position to ask from next time; it is opaque. Gap says requests were missed
// since the position asked from, because the feed dropped them or the hub
// restarted, and the page starts from the oldest request held.
type RequestPage struct {
	Requests []Request
	Next     string
	Gap      bool
}

// Request is one completed request: what its usage record carries, plus its
// sequence and completion time. a value that was not measured is absent.
type Request struct {
	Seq              uint64
	At               time.Time
	Key              string
	Run              string
	Provider         string
	Endpoint         string // the local endpoint that answered; empty for hosted
	Model            string
	Streaming        bool
	UsageReported    bool
	PromptTokens     *int `dd:"prompt_tokens,+omitempty"`
	CompletionTokens *int `dd:"completion_tokens,+omitempty"`
	TotalTokens      *int `dd:"total_tokens,+omitempty"`
	DurationS        float64
	TTFTS            *float64 `dd:"ttft_s,+omitempty"`
	TokensPerS       *float64 `dd:"tokens_per_s,+omitempty"`
	CompletionID     string
	ErrorType        string
}
