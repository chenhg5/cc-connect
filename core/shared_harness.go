package core

// SharedHarnessSession is an agent session that runs as one thread of a
// harness process shared with other sessions of the same agent. Its tool
// processes descend from the shared process, so they cannot be told apart by
// process tree or placed in a per-session cgroup.
//
// Anything that watches or reclaims sessions must treat SharedHarnessPID as
// part of the agent's baseline: never kill it for one session, and judge the
// session's activity from ThreadActivity. Killing such a session means Close:
// it interrupts and closes the thread, then kills the thread's own processes,
// leaving the shared process to the other threads.
//
// The shared process's memory cannot be split between sessions; per-session
// accounting should count only the processes in ThreadActivity's Pids.
type SharedHarnessSession interface {
	// SharedHarnessPID is the shared process, 0 while none is running.
	SharedHarnessPID() int
	// ThreadActivity returns within 2s. On timeout or error it reports
	// Active=true with the reason. Any non-baseline process under the shared
	// process that cannot be attributed to a thread makes every thread active.
	ThreadActivity() SharedThreadActivity
}

// SharedThreadActivity is one thread's activity in a shared harness.
type SharedThreadActivity struct {
	Active  bool
	Reasons []string // e.g. "turn:<id>", "child:bash pid=123", "probe_error:..."
	Pids    []int    // processes attributed to this thread
}
