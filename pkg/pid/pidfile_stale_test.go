//go:build !windows

package pid

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests cover the cross-boot and PID-recycling cases of the PID
// file, i.e. the failure mode observed on 2026-12-01: a PID file that
// survived a reboot recorded a PID that the kernel had since recycled
// for an unrelated process, and the gateway refused to start with
// "gateway is already running".
//
// See docs/design/stale-pid-file-blocks-gateway-startup.md.

// writePidFile writes raw PID file content into dir and returns its path.
func writePidFile(t *testing.T, dir string, data PidFileData) string {
	t.Helper()
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		t.Fatalf("failed to marshal pid file: %v", err)
	}
	path := filepath.Join(dir, pidFileName)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("failed to write pid file: %v", err)
	}
	return path
}

// TestClassifyRecordedProcessPreviousBoot verifies that a PID file
// written during a previous boot is stale, even when the recorded PID
// is currently occupied by a live process.
//
// This is the exact shape of the 2026-12-01 incident: the recorded PID
// 12121 belonged to the pre-reboot gateway, and after the reboot the
// kernel had recycled it for an unrelated process.
func TestClassifyRecordedProcessPreviousBoot(t *testing.T) {
	dir := tmpDir(t)

	livePID := spawnLivePicoclaw(t)

	stale := PidFileData{
		PID:        livePID,
		Token:      "deadbeef12345678deadbeef12345678",
		BootID:     "00000000-0000-0000-0000-000000000000",
		Port:       18790,
		Host:       "127.0.0.1",
		StartTicks: 1,
	}
	path := writePidFile(t, dir, stale)

	state, reason := classifyRecordedProcess(path, &stale)
	if state != recordedProcessStale {
		t.Fatalf("classifyRecordedProcess = %v (reason %q), want stale", state, reason)
	}
	if !strings.Contains(reason, "previous boot") {
		t.Errorf("reason = %q, want it to mention 'previous boot'", reason)
	}
}

// TestClassifyRecordedProcessRecycledPID verifies that a PID file whose
// recorded start time differs from the live process's start time is
// stale: the PID was recycled by another process.
func TestClassifyRecordedProcessRecycledPID(t *testing.T) {
	dir := tmpDir(t)

	livePID := spawnLivePicoclaw(t)

	bootID := currentBootID()
	if bootID == "" {
		t.Skip("boot ID unavailable in this environment")
	}

	// StartTicks deliberately wrong: the live process started at a
	// different tick count than the one recorded.
	wrong := uint64(1)
	if actual, ok := processStartTicks(livePID); ok && actual == wrong {
		wrong = actual + 1
	}

	stale := PidFileData{
		PID:        livePID,
		Token:      "deadbeef12345678deadbeef12345678",
		BootID:     bootID,
		StartTicks: wrong,
		Port:       18790,
		Host:       "127.0.0.1",
	}
	path := writePidFile(t, dir, stale)

	state, reason := classifyRecordedProcess(path, &stale)
	if state != recordedProcessStale {
		t.Fatalf("classifyRecordedProcess = %v (reason %q), want stale", state, reason)
	}
	if !strings.Contains(reason, "recycled") {
		t.Errorf("reason = %q, want it to mention 'recycled'", reason)
	}
}

// TestClassifyRecordedProcessLiveIsLive verifies the positive case: a
// PID file that matches the running process exactly is reported as
// live, so the singleton guarantee is preserved.
//
// This is the counterpart of the two tests above: the fix must not
// degrade into "always treat the PID file as stale".
func TestClassifyRecordedProcessLiveIsLive(t *testing.T) {
	dir := tmpDir(t)

	livePID := spawnLivePicoclaw(t)

	bootID := currentBootID()
	if bootID == "" {
		t.Skip("boot ID unavailable in this environment")
	}
	ticks, ok := processStartTicks(livePID)
	if !ok {
		t.Skip("start ticks unavailable in this environment")
	}

	live := PidFileData{
		PID:        livePID,
		Token:      "deadbeef12345678deadbeef12345678",
		BootID:     bootID,
		StartTicks: ticks,
		Port:       18790,
		Host:       "127.0.0.1",
	}
	path := writePidFile(t, dir, live)

	state, reason := classifyRecordedProcess(path, &live)
	if state != recordedProcessLive {
		t.Fatalf("classifyRecordedProcess = %v (reason %q), want live", state, reason)
	}
}

// TestWritePidFilePreviousBootDoesNotBlock verifies the end-to-end
// behavior: a PID file that survived a reboot must not stop the
// gateway from starting.
func TestWritePidFilePreviousBootDoesNotBlock(t *testing.T) {
	dir := tmpDir(t)

	livePID := spawnLivePicoclaw(t)

	stale := PidFileData{
		PID:    livePID,
		Token:  "deadbeef12345678deadbeef12345678",
		BootID: "00000000-0000-0000-0000-000000000000",
		Port:   18790,
		Host:   "127.0.0.1",
	}
	writePidFile(t, dir, stale)

	data, err := WritePidFile(dir, "127.0.0.1", 18790)
	if err != nil {
		t.Fatalf("WritePidFile with a previous-boot PID file failed: %v", err)
	}
	if data.PID != os.Getpid() {
		t.Errorf("PID = %d, want %d", data.PID, os.Getpid())
	}
}

// TestWritePidFileRecordsIdentity verifies that a freshly written PID
// file carries the boot ID and the process start time, which is what
// makes the cross-boot and recycling checks possible later on.
func TestWritePidFileRecordsIdentity(t *testing.T) {
	dir := tmpDir(t)

	data, err := WritePidFile(dir, "127.0.0.1", 18790)
	if err != nil {
		t.Fatalf("WritePidFile failed: %v", err)
	}

	if data.BootID == "" {
		t.Error("BootID is empty; cross-boot detection would be impossible")
	}
	if want := currentBootID(); data.BootID != want {
		t.Errorf("BootID = %q, want %q", data.BootID, want)
	}
	if data.StartTicks == 0 {
		t.Error("StartTicks is zero; PID-recycling detection would be impossible")
	}
	if want := selfStartTicks(); data.StartTicks != want {
		t.Errorf("StartTicks = %d, want %d", data.StartTicks, want)
	}

	// The written file must round-trip the same values.
	read, err := readPidFileUnlocked(filepath.Join(dir, pidFileName))
	if err != nil {
		t.Fatalf("failed to read back pid file: %v", err)
	}
	if read.BootID != data.BootID || read.StartTicks != data.StartTicks {
		t.Errorf("pid file round-trip mismatch: got boot_id=%q start_ticks=%d, want %q/%d",
			read.BootID, read.StartTicks, data.BootID, data.StartTicks)
	}
}

// TestIsPicoclawProcessUnreadableIsNotOurs verifies that a process
// whose /proc entry cannot be read is NOT reported as a picoclaw
// process.
//
// The old behavior returned true in that case, which let any PID that
// the kernel had recycled for a foreign process block gateway startup.
// On this host /proc is mounted with hidepid=invisible, so a foreign
// process is indistinguishable from ours by comm alone.
func TestIsPicoclawProcessUnreadableIsNotOurs(t *testing.T) {
	// A PID that certainly does not exist.
	const absentPID = 99999999
	if isPicoclawProcess(absentPID) {
		t.Errorf("isPicoclawProcess(%d) = true, want false for a non-existent PID", absentPID)
	}
}

// TestFilePredatesBoot verifies the fallback used for PID files written
// before the boot ID was introduced.
func TestFilePredatesBoot(t *testing.T) {
	if bootTime() == 0 {
		t.Skip("boot time unavailable in this environment")
	}

	dir := tmpDir(t)
	path := filepath.Join(dir, pidFileName)
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatalf("failed to write file: %v", err)
	}

	// A file written just now is not from a previous boot.
	if filePredatesBoot(path) {
		t.Error("filePredatesBoot = true for a file written just now, want false")
	}

	// A file with a modification time well before the boot is from a
	// previous boot.
	old := time.Unix(bootTime()-3600, 0)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Skipf("cannot set mtime: %v", err)
	}
	if !filePredatesBoot(path) {
		t.Error("filePredatesBoot = false for a file from before the boot, want true")
	}
}

// TestCurrentBootIDStable verifies that the boot ID is stable within one
// boot and non-empty.
func TestCurrentBootIDStable(t *testing.T) {
	first := currentBootID()
	if first == "" {
		t.Skip("boot ID unavailable in this environment")
	}
	second := currentBootID()
	if first != second {
		t.Errorf("boot ID changed between calls: %q then %q", first, second)
	}
	if _, err := os.Stat("/proc/sys/kernel/random/boot_id"); err != nil {
		t.Errorf("boot ID should be readable from /proc: %v", err)
	}
}

// TestProcessStartTicksMatchesSelf verifies that the start time of a
// live child differs from the parent's, which is what makes the
// recycling check meaningful.
func TestProcessStartTicksMatchesSelf(t *testing.T) {
	livePID := spawnLivePicoclaw(t)

	child, ok := processStartTicks(livePID)
	if !ok {
		t.Skip("start ticks unavailable in this environment")
	}
	parent := selfStartTicks()
	if child == parent {
		t.Errorf("child start ticks == parent start ticks (%d); the recycling check could never fire", child)
	}
}
