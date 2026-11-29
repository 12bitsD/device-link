//go:build windows

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	windowsProcessQueryLimitedInfo = 0x1000
	windowsStillActive             = 259
)

type windowsProcSnapshot struct {
	children map[uint32][]uint32
	names    map[uint32]string
}

func windowsProcessCreationTime(pid uint32) (time.Time, bool) {
	handle, err := windows.OpenProcess(windowsProcessQueryLimitedInfo, false, pid)
	if err != nil {
		return time.Time{}, false
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, created.Nanoseconds()).UTC(), true
}

func waitProcessGroupDead(cmd *exec.Cmd, startedAt time.Time, timeout time.Duration) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	rootPID := uint32(cmd.Process.Pid)
	deadline := time.Now().Add(timeout)
	for {
		alivePID, name, alive, err := windowsProcessTreeAlive(rootPID, startedAt)
		if err != nil {
			return fmt.Errorf("snapshot windows process tree: %w", err)
		}
		if !alive {
			return nil
		}
		if time.Now().After(deadline) {
			childAt, _ := windowsProcessCreationTime(alivePID)
			return fmt.Errorf(
				"windows process %d (%s, created %s, parent %d started %s) still alive",
				alivePID, name, childAt.Format(time.RFC3339Nano),
				rootPID, startedAt.Format(time.RFC3339Nano),
			)
		}
		// bits:allow(E2E_SLEEP): poll briefly for windows process tree exit
		time.Sleep(20 * time.Millisecond)
	}
}

func startWindowsSleeper(t *testing.T) (*exec.Cmd, time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 5")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	created, ok := windowsProcessCreationTime(uint32(cmd.Process.Pid))
	if !ok {
		t.Fatal("read sleeper creation time")
	}
	return cmd, created
}

func TestWindowsProcessTreeIgnoresChildCreatedBeforeRoot(t *testing.T) {
	cmd, created := startWindowsSleeper(t)
	rootPID := uint32(os.Getpid())
	pid, name, alive, err := windowsProcessTreeAlive(rootPID, created.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if alive {
		t.Fatalf("pre-existing child %d (%s) must not be attributed to a newer root at pid %d", pid, name, rootPID)
	}
	_ = cmd
}

func TestWindowsProcessTreeDetectsLiveChildCreatedAfterRoot(t *testing.T) {
	cmd, created := startWindowsSleeper(t)
	rootPID := uint32(os.Getpid())
	pid, _, alive, err := windowsProcessTreeAlive(rootPID, created.Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !alive || pid != uint32(cmd.Process.Pid) {
		t.Fatalf("expected live child %d, got pid=%d alive=%v", cmd.Process.Pid, pid, alive)
	}
}

func windowsProcessTreeAlive(rootPID uint32, _ time.Time) (uint32, string, bool, error) {
	if windowsPIDAlive(rootPID) {
		return rootPID, "dl.exe", true, nil
	}
	snap, err := snapshotProcessChildren()
	if err != nil {
		return 0, "", false, err
	}
	queue := append([]uint32{}, snap.children[rootPID]...)
	seen := map[uint32]bool{rootPID: true}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		if windowsPIDAlive(pid) {
			return pid, snap.names[pid], true, nil
		}
		queue = append(queue, snap.children[pid]...)
	}
	return 0, "", false, nil
}

func snapshotProcessChildren() (*windowsProcSnapshot, error) {
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.CloseHandle(snapshot) }()
	snap := &windowsProcSnapshot{children: make(map[uint32][]uint32), names: make(map[uint32]string)}
	var entry syscall.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for stepErr := syscall.Process32First(snapshot, &entry); stepErr == nil; stepErr = syscall.Process32Next(snapshot, &entry) {
		snap.children[entry.ParentProcessID] = append(snap.children[entry.ParentProcessID], entry.ProcessID)
		snap.names[entry.ProcessID] = syscall.UTF16ToString(entry.ExeFile[:])
	}
	return snap, nil
}

func windowsPIDAlive(pid uint32) bool {
	handle, err := syscall.OpenProcess(windowsProcessQueryLimitedInfo, false, pid)
	if err != nil {
		return false
	}
	defer func() { _ = syscall.CloseHandle(handle) }()
	var code uint32
	if exitErr := syscall.GetExitCodeProcess(handle, &code); exitErr != nil {
		return false
	}
	return code == windowsStillActive
}
