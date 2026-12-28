//go:build !unix

package cli

// WO-487@v1: access on these systems is set by access lists that a new file takes from its folder, which mode bits
// neither show nor change.
func keepPrivate(string, ...string) []string {
	return nil
}
