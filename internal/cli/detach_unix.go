//go:build unix

package cli

import "syscall"

// detached starts the background push in its own session, so it outlives the
// hook that started it and no signal to the agent's process group reaches it.
func detached() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

// pushNice is how far a push steps back from the apps the person is using. A push
// is background work that nobody waits for, but on 2026-12-04 it pinned a core for
// up to three minutes on a 16 GB Mac that was already short of memory.
const pushNice = 10

// lowerPriority makes this process yield CPU to everything else. It never fails the
// push: if the system refuses, the push runs at normal priority as before.
func lowerPriority() { _ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, pushNice) }
