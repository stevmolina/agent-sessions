//go:build !darwin

package cli

// lowerPriority does nothing off macOS. On Linux, setpriority changes one thread
// only, so the systemd unit sets Nice=10 for the whole process instead.
func lowerPriority() {}
