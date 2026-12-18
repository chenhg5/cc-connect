//go:build windows

package core

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func currentBootID() string {
	// Windows FILETIME creation ticks are wall-clock timestamps since 1601, so
	// process start times remain unique across reboots. Use the same fixed
	// marker across Go and Rust (independent of PID 4 / UAC permissions).
	return "windows-filetime"
}

func ledgerProcStartTime(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return "", false
	}
	defer func() { _ = windows.CloseHandle(h) }()

	if wait, err := windows.WaitForSingleObject(h, 0); err == nil && wait == windows.WAIT_OBJECT_0 {
		return "", false
	}
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return "", false
	}
	ticks := (uint64(creation.HighDateTime) << 32) | uint64(creation.LowDateTime)
	if ticks == 0 {
		return "", false
	}
	return strconv.FormatUint(ticks, 10), true
}

func ledgerProcPGID(pid int) int {
	return pid
}

func ledgerPIDExists(pid int) bool {
	_, ok := ledgerProcStartTime(pid)
	return ok
}

func ledgerIdentityMatches(expected ProcessIdentity) bool {
	if expected.PID <= 0 || expected.StartTime == "" {
		return false
	}
	got, ok := ledgerProcStartTime(expected.PID)
	return ok && got == expected.StartTime
}

func collectVerifiedOrphanTargets(root ChildProcessIdentity, _ string, _ string, _ string, selfPID int, protectedPIDs map[int]bool, _ bool) []ProcessIdentity {
	rootStart, err := strconv.ParseUint(strings.TrimSpace(root.StartTime), 10, 64)
	if err != nil || rootStart == 0 {
		return nil
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	byPPID := make(map[uint32][]uint32)
	if err := windows.Process32First(snap, &entry); err != nil {
		return nil
	}
	for {
		if entry.ProcessID > 1 && int(entry.ProcessID) != selfPID {
			byPPID[entry.ParentProcessID] = append(byPPID[entry.ParentProcessID], entry.ProcessID)
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}

	byPPIDInt := make(map[int][]int, len(byPPID))
	for parent, children := range byPPID {
		for _, c := range children {
			byPPIDInt[int(parent)] = append(byPPIDInt[int(parent)], int(c))
		}
	}
	protected := expandProtectedPIDs(protectedPIDs, byPPIDInt)
	if protected[root.PID] {
		return nil
	}

	var ordered []ProcessIdentity
	seen := map[uint32]bool{uint32(root.PID): true}
	queue := []uint32{uint32(root.PID)}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, child := range byPPID[parent] {
			if seen[child] || protected[int(child)] {
				continue
			}
			st, ok := ledgerProcStartTime(int(child))
			if !ok {
				continue
			}
			childStart, err := strconv.ParseUint(st, 10, 64)
			if err != nil || childStart < rootStart {
				continue
			}
			seen[child] = true
			queue = append(queue, child)
			ordered = append(ordered, ProcessIdentity{PID: int(child), StartTime: st})
		}
	}
	for i, j := 0, len(ordered)-1; i < j; i, j = i+1, j-1 {
		ordered[i], ordered[j] = ordered[j], ordered[i]
	}
	return ordered
}

func killVerifiedLedgerPID(pid int, expectedStart string) error {
	return sendVerifiedSignal(pid, expectedStart, "SIGKILL")
}

func sendVerifiedSignal(pid int, expectedStart, signal string) error {
	switch strings.ToUpper(strings.TrimSpace(signal)) {
	case "SIGTERM", "SIGKILL":
	default:
		return fmt.Errorf("unsupported signal %q", signal)
	}
	if pid <= 1 || expectedStart == "" {
		return fmt.Errorf("refusing unverified kill to pid %d", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()

	if wait, err := windows.WaitForSingleObject(h, 0); err == nil && wait == windows.WAIT_OBJECT_0 {
		return nil
	}
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return err
	}
	ticks := (uint64(creation.HighDateTime) << 32) | uint64(creation.LowDateTime)
	if strconv.FormatUint(ticks, 10) != expectedStart {
		return nil
	}
	if err := windows.TerminateProcess(h, 1); err != nil {
		if wait, werr := windows.WaitForSingleObject(h, 0); werr == nil && wait == windows.WAIT_OBJECT_0 {
			return nil
		}
		return fmt.Errorf("TerminateProcess %d: %w", pid, err)
	}
	return nil
}
