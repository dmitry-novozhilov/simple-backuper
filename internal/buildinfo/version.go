// Package buildinfo identifies the build in either frontend.
package buildinfo

import "runtime/debug"

// Version uses the git description supplied by make, or the module version
// recorded by go install. A build from a checkout may have neither.
func Version(injected string) string {
	if injected != "" {
		return injected
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}
