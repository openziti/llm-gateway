package status

// WhoAmI is what the hub tells a key about itself, whatever its level.
type WhoAmI struct {
	Name    string   // the key's name; empty with keys disabled
	Level   string   // "consumer", "read-only", or "root"
	Models  []string // every model this key may use, local and hosted
	Version string   // the hub's release version; empty for a developer build
	Hash    string   // the hub's commit; empty for a developer build
}
