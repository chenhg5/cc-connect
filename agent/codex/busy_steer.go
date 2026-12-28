package codex

import (
	"context"
	"errors"
	"fmt"

	"github.com/chenhg5/cc-connect/core"
)

var _ core.BusySteerSender = (*appServerSession)(nil)

// The app-server protocol has turn/steer, which answers with the id of the turn
// that took the input. That id is the acknowledgement the engine needs, so this
// session can report a definite delivery instead of writing blind.
func (s *appServerSession) SupportsBusySteer() bool { return true }

// SendBusySteer delivers mid-turn input through turn/steer. ctx only bounds how
// long acceptance is awaited, not the model run.
//
// The three outcomes the engine distinguishes are kept apart here. A
// SteerNotAcceptedError is only returned when the input provably never reached
// the running turn, because that error is the one thing that lets the engine
// replay the same user message onto the queue. A write failure, a timeout, a
// cancelled context or a session torn down mid-request leave delivery unknown,
// so they are reported as an unconfirmed result with a plain error.
func (s *appServerSession) SendBusySteer(ctx context.Context, text, messageID string, images []core.ImageAttachment, files []core.FileAttachment) (core.SteerResult, error) {
	if !s.alive.Load() {
		return core.SteerResult{}, &core.SteerNotAcceptedError{Err: fmt.Errorf("codex app-server: session is closed")}
	}
	if err := ctx.Err(); err != nil {
		return core.SteerResult{}, &core.SteerNotAcceptedError{Err: err}
	}

	prompt := text
	if len(files) > 0 {
		filePaths := core.SaveFilesToDiskIn(core.ResolveAttachmentDir(s.workDir, s.attachmentDir), messageID, files)
		prompt = core.AppendFileRefs(prompt, filePaths)
	}
	prompt, imagePaths, err := s.stageImages(prompt, images)
	if err != nil {
		// Staging runs before anything is written, so nothing reached the turn.
		return core.SteerResult{}, &core.SteerNotAcceptedError{Err: fmt.Errorf("codex app-server: %w", err)}
	}

	reported, expected, err := s.steerCurrentTurn(ctx, codexTurnInput(prompt, imagePaths))
	if expected == "" && err == nil {
		return core.SteerResult{}, &core.SteerNotAcceptedError{Err: fmt.Errorf("codex app-server: no turn in flight")}
	}
	if err != nil {
		var rpcErr *rpcError
		// A JSON-RPC error carries a code: the harness read the request and
		// refused it, so the input never joined the turn. rejectPending builds
		// a codeless rpcError locally when the session goes away, and that one
		// says nothing about whether the write landed first.
		if errors.As(err, &rpcErr) && rpcErr.Code != 0 {
			return core.SteerResult{}, &core.SteerNotAcceptedError{Err: fmt.Errorf("codex app-server: %w", err)}
		}
		return core.SteerResult{Disposition: core.SteerUnconfirmed}, fmt.Errorf("codex app-server: %w", err)
	}
	if reported != expected {
		// turn/steer is asked to steer one specific turn and answers with the
		// turn it actually fed, so a different id means the acknowledgement does
		// not cover this input. The same mismatch is an error in steerTurn.
		return core.SteerResult{Disposition: core.SteerUnconfirmed}, fmt.Errorf("codex app-server: turn/steer returned turn id %q, want %q", reported, expected)
	}
	// The input joined the turn the user was watching; its completion stays
	// coalesced into that turn's single terminal event.
	return core.SteerResult{Disposition: core.SteerQueued}, nil
}
