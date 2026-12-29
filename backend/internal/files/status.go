// Package files holds the shared definition of the file state machine.
// It mirrors docs/files-record.md. Change both together.
package files

import "fmt"

// Status is the lifecycle state of a file record.
type Status string

const (
	Uploading   Status = "UPLOADING"
	Uploaded    Status = "UPLOADED"
	Compressing Status = "COMPRESSING"
	Compressed  Status = "COMPRESSED"
	StoredRaw   Status = "STORED_RAW"
	Failed      Status = "FAILED"
	Restoring   Status = "RESTORING"
	Restored    Status = "RESTORED"
	Deleting    Status = "DELETING"
)

// All lists every status in a fixed order, so results are deterministic.
var All = []Status{
	Uploading, Uploaded, Compressing, Compressed, StoredRaw,
	Failed, Restoring, Restored, Deleting,
}

// transitions maps a target status to the statuses it may be entered from.
// Creating a record (none -> UPLOADING) is not a transition: it is a
// conditional put that requires the item not to exist.
var transitions = map[Status][]Status{
	Uploaded:    {Uploading},
	Compressing: {Uploaded, Failed}, // Failed: operator re-trigger (D4)
	Compressed:  {Compressing, Restoring, Restored},
	StoredRaw:   {Compressing},
	Failed:      {Compressing},
	Restoring:   {Compressed},
	Restored:    {Restoring},
	Deleting:    {Uploading, Uploaded, Compressing, Compressed, StoredRaw, Failed, Restoring, Restored, Deleting}, // D2: Deleting -> Deleting makes a retry safe
}

// Valid reports whether s is a known status.
func Valid(s Status) bool {
	for _, k := range All {
		if k == s {
			return true
		}
	}
	return false
}

// Parse converts a string (for example from DynamoDB) into a Status.
func Parse(s string) (Status, error) {
	st := Status(s)
	if !Valid(st) {
		return "", fmt.Errorf("unknown status %q", s)
	}
	return st, nil
}

// Sources returns the statuses from which `to` may be entered. Use it as the
// allowed-source list of a DynamoDB ConditionExpression. The result is a copy.
func Sources(to Status) []Status {
	src := transitions[to]
	out := make([]Status, len(src))
	copy(out, src)
	return out
}

// CanTransition reports whether from -> to is allowed.
func CanTransition(from, to Status) bool {
	for _, s := range transitions[to] {
		if s == from {
			return true
		}
	}
	return false
}
