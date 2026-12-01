//go:build windows

package pid

import (
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess                = kernel32.NewProc("OpenProcess")
	procGetExitCodeProcess         = kernel32.NewProc("GetExitCodeProcess")
	procCloseHandle                = kernel32.NewProc("CloseHandle")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
	processQueryLimitedInformation = uint32(0x1000)
	stillActive                    = uint32(259)
)

// processLiveness probes the OS for the state of the given PID.
//
// Windows has no zombie concept: a terminated process is fully reaped
// by the kernel as soon as its last handle is closed, and
// GetExitCodeProcess reports the real exit code rather than the
// STILL_ACTIVE sentinel. The PID slot is therefore never held by a
// dead-but-unreaped process, so the pidZombie state cannot occur here.
//
// The asymmetry is deliberate and documented: the zombie-aware
// detection added for Unix (see
// docs/design/stale-pid-file-blocks-gateway-startup.md) has no
// Windows counterpart, and Windows therefore keeps the pre-existing
// behaviour of "exited process => PID free".
func processLiveness(pid int) pidLiveness {
	if isProcessRunning(pid) {
		return pidAlive
	}
	return pidDead
}

// isProcessRunning checks whether a process with the given PID is alive
// on Windows using OpenProcess + GetExitCodeProcess.
func isProcessRunning(pid int) bool {
	if pid <= 0 {
		return false
	}

	handle, _, _ := procOpenProcess.Call(
		uintptr(processQueryLimitedInformation),
		0,
		uintptr(pid),
	)
	if handle == 0 {
		return false
	}
	defer procCloseHandle.Call(handle)

	var exitCode uint32
	ret, _, _ := procGetExitCodeProcess.Call(handle, uintptr(unsafe.Pointer(&exitCode)))
	if ret == 0 {
		return false
	}
	return exitCode == stillActive
}

// isPicoclawProcess uses QueryFullProcessImageNameW to confirm the
// process image name contains "picoclaw". Returns false when the name
// clearly does not match. Returns true if the query fails, falling
// back to trusting the liveness check alone.
func isPicoclawProcess(pid int) bool {
	handle, _, _ := procOpenProcess.Call(
		uintptr(processQueryLimitedInformation),
		0,
		uintptr(pid),
	)
	if handle == 0 {
		return true // cannot open — trust liveness check
	}
	defer procCloseHandle.Call(handle)

	var buf [260]uint16
	var size uint32 = 260
	ret, _, _ := procQueryFullProcessImageNameW.Call(
		uintptr(handle),
		0, // WIN32_NAME_FORMAT
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if ret == 0 {
		return true // cannot verify — trust liveness check
	}
	name := strings.ToLower(syscall.UTF16ToString(buf[:size]))
	return strings.Contains(name, "picoclaw")
}

// currentBootID returns an identifier that is unique to the current
// system boot, or an empty string when it is unavailable.
//
// Windows has no /proc/sys/kernel/random/boot_id equivalent that is
// readable without privileges, so this returns an empty string. The PID
// file then falls back to its modification time for the cross-boot
// check, exactly like PID files written before the boot ID was
// introduced.
func currentBootID() string {
	return ""
}

// bootTime returns the wall-clock time of the current boot in Unix
// seconds, or 0 when it is unavailable.
//
// Windows exposes the last boot time through the system event log and
// WMI, both of which are far more expensive and privileged than a
// /proc read. The boot ID and the PID file modification time cover the
// cross-boot case on Windows as well, so this returns 0.
func bootTime() int64 {
	return 0
}

// processStartTicks returns the start time of the given PID in clock
// ticks since boot. The second return value is false when the process
// is not visible to this user.
//
// Windows has no equivalent of the /proc start time field, so this
// always reports "not available". The PID file therefore leaves
// StartTicks at 0 on Windows and the boot-ID / modification-time check
// carries the cross-boot detection.
func processStartTicks(pid int) (uint64, bool) {
	return 0, false
}

// selfStartTicks returns the start time of the current process in clock
// ticks since boot, or 0 when it is unavailable.
func selfStartTicks() uint64 {
	return 0
}
