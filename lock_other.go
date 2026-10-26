//go:build !unix

package target

import "context"

// lockFile is a no-op where flock isn't available: programs sharing a session file must then take
// turns themselves.
func lockFile(context.Context, string) (func(), error) { return func() {}, nil }
