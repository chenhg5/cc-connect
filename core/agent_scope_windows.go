//go:build windows

package core

import (
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsKillJob struct {
	mu    sync.Mutex
	job   windows.Handle
	ended bool
}

func newWindowsKillJob(pid int) *windowsKillJob {
	if pid <= 0 {
		return nil
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil || job == 0 {
		return nil
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil
	}

	target, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		uint32(pid),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil
	}
	assigned := windows.AssignProcessToJobObject(job, target) == nil
	var rootCreated uint64
	if assigned {
		var creation, exit, kernel, user windows.Filetime
		if windows.GetProcessTimes(target, &creation, &exit, &kernel, &user) == nil {
			rootCreated = (uint64(creation.HighDateTime) << 32) | uint64(creation.LowDateTime)
		}
	}
	_ = windows.CloseHandle(target)
	if !assigned {
		_ = windows.CloseHandle(job)
		return nil
	}
	if rootCreated > 0 {
		assignJobDescendants(job, uint32(pid), rootCreated)
	}
	return &windowsKillJob{job: job}
}

// assignJobDescendants binds already-running descendants (e.g. a .cmd shim's
// real child) whose creation time >= rootCreated so PID reuse cannot attach
// unrelated processes. Mirrors T3 Code's windowsJob.ts.
func assignJobDescendants(job windows.Handle, rootPID uint32, rootCreated uint64) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	parents := make(map[uint32]uint32)
	if err := windows.Process32First(snap, &entry); err != nil {
		return
	}
	for {
		parents[entry.ProcessID] = entry.ParentProcessID
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}

	held := map[uint32]bool{rootPID: true}
	seen := map[uint32]bool{rootPID: true}
	for grew := true; grew; {
		grew = false
		for pid, ppid := range parents {
			if seen[pid] || !held[ppid] {
				continue
			}
			seen[pid] = true
			child, err := windows.OpenProcess(
				windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
				false,
				pid,
			)
			if err != nil {
				continue
			}
			var creation, exit, kernel, user windows.Filetime
			if windows.GetProcessTimes(child, &creation, &exit, &kernel, &user) == nil {
				created := (uint64(creation.HighDateTime) << 32) | uint64(creation.LowDateTime)
				if created >= rootCreated && windows.AssignProcessToJobObject(job, child) == nil {
					held[pid] = true
					grew = true
				}
			}
			_ = windows.CloseHandle(child)
		}
	}
}

func (j *windowsKillJob) pids() []int {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.ended || j.job == 0 {
		return nil
	}
	capacity := 64
	for capacity <= 65536 {
		buf := make([]byte, 8+capacity*8)
		var retLen uint32
		err := windows.QueryInformationJobObject(
			j.job,
			windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(&buf[0])),
			uint32(len(buf)),
			&retLen,
		)
		assigned := int(*(*uint32)(unsafe.Pointer(&buf[0])))
		count := int(*(*uint32)(unsafe.Pointer(&buf[4])))
		if assigned > capacity {
			capacity = assigned
			continue
		}
		if err != nil || count > capacity {
			break
		}
		out := make([]int, 0, count)
		for i := 0; i < count; i++ {
			pid := int(*(*uintptr)(unsafe.Pointer(&buf[8+i*int(unsafe.Sizeof(uintptr(0)))])))
			if pid > 0 {
				out = append(out, pid)
			}
		}
		return out
	}
	return nil
}

func (j *windowsKillJob) stop() {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.ended || j.job == 0 {
		return
	}
	j.ended = true
	_ = windows.TerminateJobObject(j.job, 1)
	_ = windows.CloseHandle(j.job)
	j.job = 0
}

type windowsJobScopeManager struct {
	project string
	mu      sync.Mutex
	jobs    map[string]*windowsKillJob
}

func newPlatformScopeManager(project, _ string, _ bool) ScopeManager {
	return &windowsJobScopeManager{
		project: project,
		jobs:    make(map[string]*windowsKillJob),
	}
}

func (w *windowsJobScopeManager) Mode() IsolationMode { return IsolationWindowsJob }
func (w *windowsJobScopeManager) Available() bool     { return true }
func (w *windowsJobScopeManager) WrapCmd(_ string, _ *exec.Cmd) (string, bool) {
	return newScopeUnitName(w.project, "job"), false
}
func (w *windowsJobScopeManager) Hold(_ string, unit string, pid int) {
	if unit == "" || pid <= 0 {
		return
	}
	w.mu.Lock()
	_, exists := w.jobs[unit]
	w.mu.Unlock()
	if exists {
		return
	}
	job := newWindowsKillJob(pid)
	if job == nil {
		return
	}
	w.mu.Lock()
	if _, exists := w.jobs[unit]; exists {
		w.mu.Unlock()
		job.stop()
		return
	}
	w.jobs[unit] = job
	w.mu.Unlock()
}
func (w *windowsJobScopeManager) StopScope(unit string) error {
	w.mu.Lock()
	job := w.jobs[unit]
	delete(w.jobs, unit)
	w.mu.Unlock()
	job.stop()
	return nil
}
func (w *windowsJobScopeManager) KillScope(unit string) error {
	return w.StopScope(unit)
}
func (w *windowsJobScopeManager) ScopeStatusFor(_, unit, _ string) ScopeStatus {
	w.mu.Lock()
	job := w.jobs[unit]
	w.mu.Unlock()
	if job == nil {
		return ScopeStatusGone
	}
	if len(job.pids()) > 0 {
		return ScopeStatusRunning
	}
	return ScopeStatusGone
}
func (w *windowsJobScopeManager) CheckOOMKilled(_, _, _ string) (bool, *ScopeOOMEvent) {
	return false, nil
}
func (w *windowsJobScopeManager) StopLeftover(_ bool) {}
func (w *windowsJobScopeManager) UnitPids(unit string) []int {
	w.mu.Lock()
	job := w.jobs[unit]
	w.mu.Unlock()
	return job.pids()
}
func (w *windowsJobScopeManager) Close() {
	w.mu.Lock()
	all := make([]*windowsKillJob, 0, len(w.jobs))
	for k, job := range w.jobs {
		all = append(all, job)
		delete(w.jobs, k)
	}
	w.mu.Unlock()
	for _, job := range all {
		job.stop()
	}
}

func wirePlatformLedgerCallbacks(_ *ProcessLedger) {}
