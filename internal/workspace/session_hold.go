package workspace

import "context"

var openSessions pathLeaseRegistry

func HoldSession(ctx context.Context, path string) (func(), error) {
	return openSessions.Use(ctx, path)
}

func sessionHeld(path string) bool {
	return openSessions.Held(path)
}
