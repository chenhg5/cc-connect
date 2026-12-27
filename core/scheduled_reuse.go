package core

import (
	"context"
	"fmt"
	"time"
)

// scheduledAdmissionContext scopes admission to a scheduler run and the engine
// lifecycle. Engines without a runtime context can still reject invalid jobs.
func (e *Engine) scheduledAdmissionContext() (context.Context, context.CancelFunc) {
	if e.ctx == nil {
		return context.WithCancel(context.Background())
	}
	return context.WithCancel(e.ctx)
}

// lockScheduledForeground retries only turn admission. Once a job has the lock,
// the usual turn owns it and this code never repeats agent execution or delivery.
func (sm *SessionManager) lockScheduledForeground(ctx context.Context, key string) (*Lane, *Session, uint64, error) {
	const busyWait = 5 * time.Second
	waitCtx, cancel := context.WithTimeout(ctx, busyWait)
	defer cancel()
	retry := time.NewTicker(50 * time.Millisecond)
	defer retry.Stop()

	for waitCtx.Err() == nil {
		// A chat can switch foreground lanes or sessions while the job waits.
		lane := sm.ForegroundLane(key)
		session := sm.GetOrCreateActive(lane.Key)
		if gen, ok := session.TryLock(); ok {
			if waitCtx.Err() == nil {
				return lane, session, gen, nil
			}
			session.UnlockWithoutUpdate(gen)
			break
		}
		select {
		case <-waitCtx.Done():
		case <-retry.C:
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	return nil, nil, 0, fmt.Errorf("session %q is busy after waiting %v", key, busyWait)
}
