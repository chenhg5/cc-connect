package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func (s *appServerSession) handleAsyncUserInput(item map[string]any) bool {
	if item["delivery"] != "async" {
		return false
	}
	var input []struct {
		Title   string   `json:"title"`
		Options []string `json:"options"`
	}
	raw, err := json.Marshal(item["questions"])
	if err == nil {
		err = json.Unmarshal(raw, &input)
	}
	var questions []core.UserQuestion
	if err == nil {
		for _, in := range input {
			if strings.TrimSpace(in.Title) == "" {
				continue
			}
			q := core.UserQuestion{Question: in.Title}
			for _, option := range in.Options {
				q.Options = append(q.Options, core.UserQuestionOption{Label: option})
			}
			questions = append(questions, q)
		}
	}
	id, _ := item["id"].(string)
	if id != "" && len(questions) > 0 {
		s.emit(core.Event{Type: core.EventUserInputRequest, RequestID: id, Questions: questions})
	} else if text, _ := item["text"].(string); strings.TrimSpace(text) != "" {
		s.emit(core.Event{Type: core.EventText, Content: text})
	}
	return true
}

func (s *appServerSession) SteerUserInput(prompt string) (bool, error) {
	reported, expected, err := s.steerCurrentTurn(s.ctx, codexTurnInput(prompt, nil))
	if expected == "" && err == nil {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("codex app-server answer async question: %w", err)
	}
	if reported != expected {
		return false, fmt.Errorf("codex app-server answer returned turn %q, want %q", reported, expected)
	}
	return true, nil
}

// steerCurrentTurn posts input into the turn that is currently in flight.
//
// It returns the turn id the harness reported together with the turn id that was
// asked for, so callers can check the input reached the turn the user was
// watching. When no turn is in flight both ids are empty and the error is nil.
//
// ctx only bounds how long acceptance is awaited, not the model run. The error
// is returned unwrapped so callers can classify it and add their own context.
func (s *appServerSession) steerCurrentTurn(ctx context.Context, input []map[string]any) (string, string, error) {
	s.stateMu.Lock()
	expected := s.currentTurn
	s.stateMu.Unlock()
	if expected == "" {
		return "", "", nil
	}
	params := map[string]any{
		"threadId":       s.CurrentSessionID(),
		"expectedTurnId": expected,
		"input":          input,
	}
	timeout := appServerRequestTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout = remaining
		}
	}
	var response turnSteerResponse
	if err := s.requestWithTimeout("turn/steer", params, &response, timeout); err != nil {
		if isStaleSteerTurnError(err) {
			s.stateMu.Lock()
			if s.currentTurn == expected {
				// A turn can finish before its delayed turn/start response is
				// installed. Do not strand every later message on a stale ID;
				// the next user message gets a normal turn/start instead.
				s.currentTurn = ""
				s.turnRevision++
			}
			s.stateMu.Unlock()
		}
		return "", expected, err
	}
	return response.TurnID, expected, nil
}

var _ core.UserInputSteerer = (*appServerSession)(nil)
