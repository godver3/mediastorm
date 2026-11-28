// Package transcodepolicy carries, in a request's context, the encodes a trusted in-process caller
// (the Jellyfin bridge, whose own switches can override the server-wide ones) allows although the
// server-wide "Disable Video/Audio Transcoding" settings refuse them. A context value cannot come
// from an HTTP client: a request from outside never carries one.
package transcodepolicy

import "context"

// Allow lists the encodes allowed despite the server-wide settings.
type Allow struct {
	Video bool
	Audio bool
}

type allowKey struct{}

// With returns ctx carrying a.
func With(ctx context.Context, a Allow) context.Context {
	if !a.Video && !a.Audio {
		return ctx
	}
	return context.WithValue(ctx, allowKey{}, a)
}

// From returns what ctx allows (nothing by default).
func From(ctx context.Context) Allow {
	if ctx == nil {
		return Allow{}
	}
	a, _ := ctx.Value(allowKey{}).(Allow)
	return a
}
