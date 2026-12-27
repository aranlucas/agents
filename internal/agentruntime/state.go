package agentruntime

import (
	json "encoding/json/v2"
	"maps"
	"slices"

	"google.golang.org/adk/v2/session"
)

// StateMap produces the JSON-shaped defaults used when creating an ADK session.
func StateMap(value any) map[string]any {
	encoded, _ := json.Marshal(value)
	var values map[string]any
	_ = json.Unmarshal(encoded, &values)
	return values
}

// SetState writes every value into the session state, stopping at the first
// error. Keys are written in sorted order, so a failure always leaves the same
// keys written.
func SetState(state session.State, values map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if err := state.Set(key, values[key]); err != nil {
			return err
		}
	}
	return nil
}

func ReadState[T any](source session.ReadonlyState, defaults T) T {
	values := make(map[string]any)
	if source != nil {
		maps.Insert(values, source.All())
	}
	return DecodeState(values, defaults)
}

// DecodeState overlays persisted JSON-shaped values on domain defaults. The
// existing tolerant read contract retains defaults on encoding failure and any
// fields decoded before an invalid value; domain normalization stays with callers.
func DecodeState[T any](values map[string]any, defaults T) T {
	encoded, err := json.Marshal(values)
	if err == nil {
		_ = json.Unmarshal(encoded, &defaults)
	}
	return defaults
}
