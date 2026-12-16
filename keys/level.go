package keys

import "fmt"

// Level is what a key may do beyond inference. it governs only the status
// surface, control included; allowed_models and allowed_routes go on governing inference.
type Level int

const (
	// LevelConsumer is the zero value: inference, and asking what the key is.
	// every record that does not come from the gateway's own config is a consumer.
	LevelConsumer Level = iota
	// LevelReadOnly may also read the status snapshot and window.
	LevelReadOnly
	// LevelRoot may also read the request feed, and who claimed a GPU or
	// started and stopped an engine, and may start and stop engines and claim
	// GPUs.
	LevelRoot
)

// ParseLevel parses a config entry's level. an omitted level is a consumer.
func ParseLevel(value string) (Level, error) {
	switch value {
	case "", "consumer":
		return LevelConsumer, nil
	case "read-only":
		return LevelReadOnly, nil
	case "root":
		return LevelRoot, nil
	}
	return LevelConsumer, fmt.Errorf("unknown level '%s' (expected 'consumer', 'read-only', or 'root')", value)
}

// String returns the level as config spells it.
func (l Level) String() string {
	switch l {
	case LevelConsumer:
		return "consumer"
	case LevelReadOnly:
		return "read-only"
	case LevelRoot:
		return "root"
	}
	return fmt.Sprintf("level(%d)", int(l))
}
