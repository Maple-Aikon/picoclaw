//go:build !windows

package pid

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// processLiveness probes the OS for the state of the given PID.
//
// Order matters here. signal(0) is a cheap existence check, so it is
// tried first; only when it succeeds do we pay for reading
// /proc/<pid>/stat to tell a live process apart from a zombie.
//
// A zombie still occupies its PID slot and still answers signal(0),
// so it must be detected explicitly — see isZombie.
func processLiveness(pid int) pidLiveness {
	if pid <= 0 {
		return pidDead
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return pidDead
	}
	// Signal(0) does not kill the process but checks existence on Unix.
	if err = p.Signal(syscall.Signal(0)); err != nil {
		var errno syscall.Errno
		// EPERM means the process exists but we are not allowed to
		// signal it — it is alive, just foreign.
		if errors.As(err, &errno) && errno == syscall.EPERM {
			return pidAlive
		}
		return pidDead
	}
	// The PID slot is occupied, but the process behind it may already
	// have exited without being reaped.
	if isZombie(pid) {
		return pidZombie
	}
	return pidAlive
}

// isZombie reports whether the given PID is a zombie (state 'Z' in
// /proc/<pid>/stat). The kernel has not reaped the entry yet but
// the process is dead and cannot own the PID file.
func isZombie(pid int) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		// Cannot read stat — assume not zombie (signal(0) just told
		// us the PID is alive).
		return false
	}
	return isZombieFromStat(string(raw))
}

// isZombieFromStat is defined in pidfile_stat.go (platform-neutral).

// isProcessRunning checks whether a process with the given PID is alive
// on Unix-like systems.
//
// A zombie counts as NOT running: it has already exited, it owns no
// port and it cannot be the gateway. Treating it as alive is what let
// a stale PID file block gateway startup.
func isProcessRunning(pid int) bool {
	return processLiveness(pid) == pidAlive
}

// isPicoclawProcess reads /proc/<pid>/comm to confirm the process name
// contains "picoclaw". Returns false when the comm file can be read and
// the name does not match (e.g., PID was reused by an unrelated process).
//
// When the comm file cannot be read the process belongs to a different
// user and can therefore never be this installation's gateway: a
// gateway always runs as the user that started it, so its /proc entry
// is always readable.
//
// The previous behavior (report true when the file is unreadable) let
// a PID file that survived a reboot block startup whenever the kernel
// had recycled the recorded PID for a process owned by another user.
// That is exactly what happened on 2026-12-01: the recorded PID 12121
// had been reused by an unrelated foreign process, /proc/12121 was
// unreadable because /proc is mounted with hidepid=invisible, and the
// gateway refused to start with "gateway is already running".
func isPicoclawProcess(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return false // not visible to this user, so not our gateway
	}
	return strings.Contains(strings.TrimSpace(string(data)), "picoclaw")
}

// currentBootID returns an identifier that is unique to the current
// kernel boot, or an empty string when it is unavailable. The value
// changes on every reboot.
func currentBootID() string {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// bootTime returns the wall-clock time of the current boot in Unix
// seconds, or 0 when it is unavailable.
func bootTime() int64 {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(raw))
	for i, field := range fields {
		if field != "btime" || i+1 >= len(fields) {
			continue
		}
		var seconds int64
		for _, r := range fields[i+1] {
			if r < '0' || r > '9' {
				return 0
			}
			seconds = seconds*10 + int64(r-'0')
		}
		return seconds
	}
	return 0
}

// processStartTicks returns the start time of the given PID in clock
// ticks since boot. The second return value is false when the process
// is not visible to this user.
//
// The start time identifies one specific process incarnation: when a
// PID is recycled, the new occupant has a different start time, which
// is what tells a recorded gateway apart from an unrelated process
// that took over its PID.
func processStartTicks(pid int) (uint64, bool) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	// The comm field may contain spaces and parentheses; the state field
	// is the byte right after the LAST closing parenthesis. Field 22
	// (starttime) is then the 20th value after it.
	rparen := strings.LastIndex(string(raw), ")")
	if rparen < 0 || rparen+2 >= len(raw) {
		return 0, false
	}
	fields := strings.Fields(string(raw)[rparen+2:])
	const startTimeIndex = 19 // field 22 overall
	if len(fields) <= startTimeIndex {
		return 0, false
	}
	var ticks uint64
	for _, r := range fields[startTimeIndex] {
		if r < '0' || r > '9' {
			return 0, false
		}
		ticks = ticks*10 + uint64(r-'0')
	}
	return ticks, true
}

// selfStartTicks returns the start time of the current process in clock
// ticks since boot, or 0 when it is unavailable.
func selfStartTicks() uint64 {
	ticks, ok := processStartTicks(os.Getpid())
	if !ok {
		return 0
	}
	return ticks
}
