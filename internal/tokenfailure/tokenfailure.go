// Package tokenfailure tells whether a request failed because the SDK couldn't get an
// access token for it. The error alone can't always tell: when an http.Client's Timeout
// fires, the client replaces the transport's error with one that keeps only its message.
package tokenfailure

import (
	"context"
	"sync/atomic"
)

type markerKey struct{}

// Marker records whether a request made with its context failed to get an access token.
type Marker struct {
	failed atomic.Bool
}

// WithMarker returns a context that records token failures in the returned Marker. Only
// requests made with this context (or a context derived from it) are recorded.
func WithMarker(ctx context.Context) (context.Context, *Marker) {
	marker := &Marker{}
	return context.WithValue(ctx, markerKey{}, marker), marker
}

// Mark records a token failure for a request made with ctx. It does nothing if ctx has no
// Marker.
func Mark(ctx context.Context) {
	if marker, ok := ctx.Value(markerKey{}).(*Marker); ok {
		marker.failed.Store(true)
	}
}

// Marked reports whether a request made with the marker's context failed to get a token.
func (m *Marker) Marked() bool {
	return m.failed.Load()
}
