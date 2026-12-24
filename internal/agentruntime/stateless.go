package agentruntime

import "context"

type statelessKey struct{}

// WithStateless marks a run, such as a suggestion, that must not leave
// anything behind for the person.
func WithStateless(ctx context.Context) context.Context {
	return context.WithValue(ctx, statelessKey{}, true)
}

// IsStateless reports whether ctx belongs to a run marked by WithStateless.
func IsStateless(ctx context.Context) bool {
	stateless, _ := ctx.Value(statelessKey{}).(bool)
	return stateless
}
