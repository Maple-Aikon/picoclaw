package pid

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/logger"
)

const pidFileName = ".picoclaw.pid"

var errInvalidPidFile = errors.New("invalid pid file")

// PidFileData is the JSON structure stored in the PID file.
type PidFileData struct {
	PID     int    `json:"pid"`
	Token   string `json:"token"`
	Version string `json:"version"`
	Port    int    `json:"port"`
	Host    string `json:"host"`

	// BootID identifies the kernel boot in which the recorded process
	// was started. It changes on every reboot, so a PID file whose
	// BootID differs from the current one was written before the last
	// reboot and therefore cannot refer to a live process.
	//
	// Empty for PID files written by older versions, and for platforms
	// where the boot ID is unavailable.
	BootID string `json:"boot_id,omitempty"`

	// StartTicks is the start time of the recorded process in clock
	// ticks since boot. Together with BootID it identifies one specific
	// process incarnation: when the PID is later reused, the start time
	// changes, which lets the recorded gateway be told apart from the
	// unrelated process that took over its PID.
	//
	// Zero for PID files written by older versions, and for platforms
	// where the start time is unavailable.
	StartTicks uint64 `json:"start_ticks,omitempty"`
}

var pidMu sync.Mutex

// pidLiveness describes the state of a recorded PID as seen by the OS.
//
// The distinction between pidAlive and pidZombie matters: a zombie
// still occupies its PID slot, still answers signal(0) and still keeps
// its /proc/<pid>/comm name, but it has already exited and can do no
// work. Treating a zombie as a live gateway is what allowed a stale
// PID file to block gateway startup.
//
// See docs/design/stale-pid-file-blocks-gateway-startup.md.
type pidLiveness int

const (
	// pidDead means no process occupies that PID any more.
	pidDead pidLiveness = iota
	// pidZombie means the process has exited but its parent has not
	// reaped it yet. The PID slot is still occupied and will only be
	// released when the parent reaps it.
	pidZombie
	// pidAlive means a live process occupies that PID.
	pidAlive
)

// processLiveness probes the OS for the state of the given PID.
// Implemented per platform in pidfile_unix.go / pidfile_windows.go.

// pidFilePath returns the absolute path for the PID file given the home directory.
func pidFilePath(homePath string) string {
	return filepath.Join(homePath, pidFileName)
}

// generateToken creates a cryptographically random 32-character hex token.
func generateToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// Fallback to something pseudo-random if crypto/rand fails
		return fmt.Sprintf("%032x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// recordedProcessState describes what the PID recorded in a PID file
// refers to.
type recordedProcessState int

const (
	// recordedProcessStale means the recorded PID cannot be a live
	// gateway of this installation, so the PID file may be removed.
	recordedProcessStale recordedProcessState = iota
	// recordedProcessLive means the recorded PID is a live picoclaw
	// process and startup must be refused.
	recordedProcessLive
)

// classifyRecordedProcess decides whether the PID recorded in the PID
// file still refers to a live picoclaw gateway of this installation.
//
// It reports recordedProcessLive only when the recorded process is
// positively identified as the very process incarnation that wrote the
// file. Everything that cannot be positively confirmed is reported as
// stale, because the gateway binds its port BEFORE this check runs
// (see pkg/gateway/gateway.go) and the OS therefore already guarantees
// that no second gateway can serve the same port.
//
// The checks, in order:
//
//  1. PID 1 is always stale (a container leftover on a shared volume).
//  2. A dead or zombie process is stale. A zombie has already exited
//     but still occupies its PID slot and still answers signal(0).
//  3. A PID file written before the current boot is stale: the
//     recorded process cannot have survived the reboot. The boot ID
//     detects this for files written by current versions; for older
//     files that carry no boot ID the file's modification time is
//     compared against the boot time instead.
//  4. A PID whose start time differs from the recorded one was
//     recycled by an unrelated process and is therefore stale.
//  5. A process whose /proc entry cannot be read belongs to another
//     user and can never be this installation's gateway, so it is
//     stale. A gateway of this installation always runs as the same
//     user, so its /proc entry is always readable.
//  6. A process that is not named picoclaw is stale.
//
// See docs/design/stale-pid-file-blocks-gateway-startup.md.
func classifyRecordedProcess(pidPath string, data *PidFileData) (recordedProcessState, string) {
	if data == nil || data.PID <= 0 {
		return recordedProcessStale, "pid file holds no usable PID"
	}

	// PID 1 is typically init/systemd on the host or the entrypoint
	// inside a container. When a container stops and leaves behind a
	// PID file on a shared volume, the host's PID 1 (init) would pass
	// the liveness check and block new gateway starts.
	if data.PID == 1 && os.Getpid() != 1 {
		return recordedProcessStale, "PID 1 is always treated as stale"
	}

	switch processLiveness(data.PID) {
	case pidDead:
		return recordedProcessStale, "process not running"
	case pidZombie:
		return recordedProcessStale, "process is a zombie (already exited, not reaped)"
	}

	// A PID file written before the current boot cannot refer to a
	// process that still exists: the recorded process died with the
	// previous kernel session, and the PID has most likely been
	// recycled by an unrelated process since.
	if data.BootID != "" {
		if current := currentBootID(); current != "" && current != data.BootID {
			return recordedProcessStale, "pid file was written in a previous boot"
		}
	} else if filePredatesBoot(pidPath) {
		return recordedProcessStale, "pid file was written in a previous boot"
	}

	// The recorded start time pins the PID to one specific process
	// incarnation. If it differs, the PID has been recycled.
	if data.StartTicks != 0 {
		ticks, ok := processStartTicks(data.PID)
		if !ok {
			return recordedProcessStale, "process is not visible to this user"
		}
		if ticks != data.StartTicks {
			return recordedProcessStale, "PID was recycled by another process"
		}
	}

	if !isPicoclawProcess(data.PID) {
		return recordedProcessStale, "process is not picoclaw"
	}

	return recordedProcessLive, ""
}

// filePredatesBoot reports whether the PID file was last modified
// before the current boot started. It is only consulted for PID files
// written by versions that did not record a boot ID.
//
// A one-minute tolerance absorbs clock adjustments made right after
// boot; anything older than that is unambiguously from a previous boot.
func filePredatesBoot(pidPath string) bool {
	bt := bootTime()
	if bt == 0 {
		return false
	}
	info, err := os.Stat(pidPath)
	if err != nil {
		return false
	}
	const toleranceSeconds = 60
	return info.ModTime().Unix() < bt-toleranceSeconds
}

// WritePidFile creates (or overwrites) the PID file atomically.
// It returns an error if another gateway instance appears to be running
// (a valid PID file exists with a live process).
func WritePidFile(homePath, host string, port int) (*PidFileData, error) {
	pidMu.Lock()
	defer pidMu.Unlock()

	pidPath := pidFilePath(homePath)

	// Check for existing PID file → singleton enforcement.
	if data, err := readPidFileUnlocked(pidPath); err == nil {
		if os.Getpid() != data.PID {
			logger.Infof("found pid file (PID: %d, version: %s)", data.PID, data.Version)
			state, reason := classifyRecordedProcess(pidPath, data)
			if state == recordedProcessLive {
				return nil, fmt.Errorf("gateway is already running (PID: %d, version: %s)", data.PID, data.Version)
			}
			logger.Warnf("found pid file (PID: %d) is stale (%s) so will remove the pid file: %s",
				data.PID, reason, pidPath)
		}
		// Stale PID file; the recorded process cannot be a live gateway
		// of this installation → clean up.
		os.Remove(pidPath)
	}

	data := &PidFileData{
		PID:        os.Getpid(),
		Version:    config.GetVersion(),
		Port:       port,
		Host:       host,
		BootID:     currentBootID(),
		StartTicks: selfStartTicks(),
	}

	token := generateToken()
	data.Token = token

	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to marshal pid file: %w", err)
	}

	// Ensure parent directory exists.
	dir := filepath.Dir(pidPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create pid directory: %w", err)
	}

	// Write atomically via temp file + rename.
	tmp := pidPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return nil, fmt.Errorf("failed to write pid file: %w", err)
	}
	if err := os.Rename(tmp, pidPath); err != nil {
		os.Remove(tmp)
		return nil, fmt.Errorf("failed to rename pid file: %w", err)
	}
	logger.Debugf("wrote pid file: %s success", pidPath)

	return data, nil
}

// ReadPidFileWithCheck reads the PID file and additionally checks if
// the recorded process is still alive. Returns nil if the file is
// missing, unreadable, or the process has exited.
func ReadPidFileWithCheck(homePath string) *PidFileData {
	pidMu.Lock()
	defer pidMu.Unlock()

	pidPath := pidFilePath(homePath)
	data, err := readPidFileUnlocked(pidPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		if errors.Is(err, errInvalidPidFile) {
			logger.Warnf("invalid pid file, remove it: %s (%v)", pidPath, err)
			_ = os.Remove(pidPath)
			return nil
		}
		logger.Debugf("failed to read pid file: %s", err)
		return nil
	}

	// Treat PID 1 as stale when we are not PID 1 ourselves (container
	// leftover on a shared volume — host PID 1 is init, not gateway).
	if data.PID == 1 && os.Getpid() != 1 {
		logger.Debugf("stale container PID 1, remove pid file: %s", pidPath)
		os.Remove(pidPath)
		return nil
	}

	// A zombie has already exited but still occupies its PID slot, so it
	// owns no port and cannot serve the gateway. Treat it like a dead
	// process and clean the PID file up.
	// See docs/design/stale-pid-file-blocks-gateway-startup.md.
	switch processLiveness(data.PID) {
	case pidZombie:
		logger.Debugf("process is a zombie (already exited), remove pid file: %s", pidPath)
		os.Remove(pidPath)
		return nil
	case pidDead:
		logger.Debugf("process not running, remove pid file: %s", pidPath)
		os.Remove(pidPath)
		return nil
	case pidAlive:
	}

	return data
}

// RemovePidFile deletes the PID file (e.g. on graceful shutdown).
func RemovePidFile(homePath string) {
	pidMu.Lock()
	defer pidMu.Unlock()

	pidPath := pidFilePath(homePath)
	// Only remove if the PID matches our own process (avoid deleting
	// a file that belongs to a newer gateway instance).
	if data, err := readPidFileUnlocked(pidPath); err == nil {
		if data.PID != os.Getpid() {
			return
		}
	}

	logger.Infof("remove pid file: %s", pidPath)
	os.Remove(pidPath)
}

// RemovePidFileIfPID deletes the PID file only when the recorded PID matches
// expectedPID. It returns true when the file is removed successfully.
func RemovePidFileIfPID(homePath string, expectedPID int) bool {
	if expectedPID <= 0 {
		return false
	}

	pidMu.Lock()
	defer pidMu.Unlock()

	pidPath := pidFilePath(homePath)
	data, err := readPidFileUnlocked(pidPath)
	if err != nil {
		return false
	}
	if data.PID != expectedPID {
		return false
	}
	if err := os.Remove(pidPath); err != nil {
		return false
	}
	return true
}

// readPidFileUnlocked reads the PID file without acquiring the lock.
// Caller must hold pidMu.
func readPidFileUnlocked(pidPath string) (*PidFileData, error) {
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return nil, err
	}

	var data PidFileData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidPidFile, err)
	}

	// Validate PID is a positive integer.
	if data.PID <= 0 {
		return nil, fmt.Errorf("%w: pid=%d", errInvalidPidFile, data.PID)
	}

	return &data, nil
}
