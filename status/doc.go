// Package status holds the wire types of the hub's status surface, served
// under /gateway/v1. it holds types and nothing else, and imports no
// application package, so the gateway fills them and any reader can decode
// them without the gateway's dependencies.
//
// every type is bound with dd: field names in dd's snake case, times as
// RFC 3339, durations as float seconds named _s, and a measurement that was
// not taken as a nil pointer, absent from the wire rather than zero.
package status
