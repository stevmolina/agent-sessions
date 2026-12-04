//go:build darwin

package cli

import "syscall"

// pushNice is how far a push steps back from the apps the person is using. A push
// is background work that nobody waits for, but on 2026-12-04 it pinned a core for
// up to three minutes on a 16 GB Mac that was already short of memory.
const pushNice = 10

// lowerPriority makes this process yield CPU to everything else. On macOS the
// priority covers every thread of the process. It never fails the push: if the
// system refuses, the push runs at normal priority as before.
func lowerPriority() { _ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, pushNice) }
