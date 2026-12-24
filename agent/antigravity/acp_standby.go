package antigravity

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	defaultAgyWarmStandbyTTL   = 90 * time.Second
	minAgyWarmStandbyTTL       = 10 * time.Second
	maxAgyWarmStandbyTTL       = 10 * time.Minute
	agyWarmStandbyInitTimeout  = 15 * time.Second
	agyWarmStandbyCloseTimeout = 5 * time.Second
	agyACPReadEOFWaitGrace     = 200 * time.Millisecond
)

type agyACPStandbyState int

const (
	standbySlotWarming agyACPStandbyState = iota
	standbySlotReady
	standbySlotClaimed
)

// agyACPStandbySpec captures every spawn attribute that shapes an `agy acp`
// OS process. Because Antigravity ACP binds workspace instructions and OS
// environment per process, a standby process may only be claimed when the
// entire spec (binary, args, work_dir, and canonicalized env) matches exactly.
type agyACPStandbySpec struct {
	Bin     string
	Args    []string
	WorkDir string
	Env     []string
	Key     string
}

func canonicalStandbyEnv(env []string) []string {
	if len(env) == 0 {
		return nil
	}
	byKey := make(map[string]string, len(env))
	var bare []string
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			byKey[k] = kv
		} else if kv != "" {
			bare = append(bare, kv)
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	sort.Strings(bare)
	out := make([]string, 0, len(keys)+len(bare))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	out = append(out, bare...)
	return out
}

func buildAgyACPStandbySpec(command string, acpArgs []string, absWorkDir string, extraEnv []string) agyACPStandbySpec {
	merged := canonicalStandbyEnv(core.MergeEnv(os.Environ(), extraEnv))
	spec := agyACPStandbySpec{
		Bin:     command,
		Args:    append([]string(nil), acpArgs...),
		WorkDir: absWorkDir,
		Env:     merged,
	}
	raw, _ := json.Marshal(struct {
		Bin     string   `json:"bin"`
		Args    []string `json:"args"`
		WorkDir string   `json:"work_dir"`
		Env     []string `json:"env"`
	}{
		Bin:     spec.Bin,
		Args:    spec.Args,
		WorkDir: spec.WorkDir,
		Env:     spec.Env,
	})
	sum := sha256.Sum256(raw)
	spec.Key = "agy-standby:" + hex.EncodeToString(sum[:])[:12]
	return spec
}

func resolveStandbyStateRoot(env []string) string {
	var geminiDir, homeDir string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			switch k {
			case "AGY_GEMINI_DIR":
				if dir := strings.TrimSpace(v); dir != "" {
					geminiDir = filepath.Clean(dir)
				}
			case "HOME":
				if dir := strings.TrimSpace(v); dir != "" {
					homeDir = filepath.Clean(dir)
				}
			}
		}
	}
	if geminiDir != "" {
		return geminiDir
	}
	if homeDir != "" {
		return filepath.Join(homeDir, ".gemini")
	}
	return ""
}

type agyACPStandbySlot struct {
	spec                       agyACPStandbySpec
	cmd                        *exec.Cmd
	stdin                      io.WriteCloser
	cancel                     context.CancelFunc
	exited                     chan struct{}
	stopCh                     chan struct{}
	supportsClose              bool
	supportsSystemPromptAppend bool
	nextID                     int64

	mu             sync.Mutex
	state          agyACPStandbyState
	warmLines      chan []byte
	warmDone       chan struct{}
	warmDoneOnce   sync.Once
	claimedLines   chan []byte
	waitErr        error
	scanErr        error
	exitedFlag     bool
	stopOnce       sync.Once
	closeStdinOnce sync.Once
}

func newAgyACPStandbySlot(spec agyACPStandbySpec, onUnexpectedExit func(*agyACPStandbySlot)) (*agyACPStandbySlot, error) {
	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, spec.Bin, spec.Args...)
	cmd.Dir = spec.WorkDir
	cmd.Env = append([]string(nil), spec.Env...)
	cmd.WaitDelay = time.Second

	stdin, err := cmd.StdinPipe()
	if err != nil {
		procCancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		procCancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		procCancel()
		return nil, fmt.Errorf("antigravity ACP standby start: %w", err)
	}

	slot := &agyACPStandbySlot{
		spec:      spec,
		cmd:       cmd,
		stdin:     stdin,
		cancel:    procCancel,
		exited:    make(chan struct{}),
		stopCh:    make(chan struct{}),
		state:     standbySlotWarming,
		warmLines: make(chan []byte, 64),
		warmDone:  make(chan struct{}),
	}
	go slot.readLoop(stdout, onUnexpectedExit)
	return slot, nil
}

func (s *agyACPStandbySlot) pid() int {
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

func (s *agyACPStandbySlot) isExited() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitedFlag
}

func (s *agyACPStandbySlot) exitError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waitErr != nil {
		return s.waitErr
	}
	if s.scanErr != nil {
		return s.scanErr
	}
	return io.EOF
}

func (s *agyACPStandbySlot) closeStdin() {
	s.closeStdinOnce.Do(func() {
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
	})
}

func (s *agyACPStandbySlot) signalStop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
}

func (s *agyACPStandbySlot) terminate() {
	if s == nil {
		return
	}
	s.signalStop()
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *agyACPStandbySlot) stop() {
	if s == nil {
		return
	}
	s.signalStop()
	s.closeStdin()
	timer := time.NewTimer(300 * time.Millisecond)
	select {
	case <-s.exited:
		timer.Stop()
		if s.cancel != nil {
			s.cancel()
		}
		return
	case <-timer.C:
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	killTimer := time.NewTimer(2 * time.Second)
	select {
	case <-s.exited:
	case <-killTimer.C:
	}
	killTimer.Stop()
}

func (s *agyACPStandbySlot) attach() (<-chan []byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exitedFlag || s.state != standbySlotReady {
		return nil, false
	}
	ch := make(chan []byte, 256)
	s.claimedLines = ch
	s.state = standbySlotClaimed
	return ch, true
}

func (s *agyACPStandbySlot) readLoop(stdout io.ReadCloser, onUnexpectedExit func(*agyACPStandbySlot)) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		s.mu.Lock()
		st := s.state
		warmCh := s.warmLines
		claimedCh := s.claimedLines
		s.mu.Unlock()

		switch st {
		case standbySlotWarming:
			if warmCh != nil {
				select {
				case warmCh <- line:
				case <-s.warmDone:
				case <-s.stopCh:
				}
			}
		case standbySlotClaimed:
			if claimedCh != nil {
				select {
				case claimedCh <- line:
				case <-s.stopCh:
				}
			}
		case standbySlotReady:
			// Discard unsolicited lines while idle so stdout pipe cannot stall.
		}
	}
	scanErr := scanner.Err()
	s.closeStdin()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- s.cmd.Wait()
	}()
	var waitErr error
	exited := false
	timer := time.NewTimer(agyACPReadEOFWaitGrace)
	select {
	case waitErr = <-waitDone:
		exited = true
	case <-timer.C:
	}
	timer.Stop()
	if !exited {
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		waitErr = <-waitDone
	}

	s.mu.Lock()
	s.scanErr = scanErr
	s.waitErr = waitErr
	s.exitedFlag = true
	if s.warmLines != nil {
		close(s.warmLines)
		s.warmLines = nil
	}
	if s.claimedLines != nil {
		close(s.claimedLines)
		s.claimedLines = nil
	}
	st := s.state
	s.mu.Unlock()
	close(s.exited)

	if st == standbySlotReady && onUnexpectedExit != nil {
		onUnexpectedExit(s)
	}
}

func (s *agyACPStandbySlot) warm(ctx context.Context) error {
	s.mu.Lock()
	warmCh := s.warmLines
	s.mu.Unlock()
	if warmCh == nil {
		return fmt.Errorf("antigravity ACP standby warm channel unavailable")
	}

	initResult, err := s.warmCall(ctx, warmCh, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "cc-connect", "version": "1"},
	}, agyWarmStandbyInitTimeout)
	if err != nil {
		return err
	}

	s.supportsClose = parseInitSupportsSessionClose(initResult)
	s.supportsSystemPromptAppend = parseInitSupportsSystemPromptAppend(initResult)
	if s.supportsClose {
		newResult, err := s.warmCall(ctx, warmCh, "session/new", map[string]any{
			"cwd":        s.spec.WorkDir,
			"mcpServers": []any{},
		}, agyWarmStandbyInitTimeout)
		if err != nil {
			return err
		}
		var created struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(newResult, &created); err == nil && created.SessionID != "" {
			if _, err := s.warmCall(ctx, warmCh, "session/close", map[string]any{
				"sessionId": created.SessionID,
			}, agyWarmStandbyCloseTimeout); err != nil {
				return err
			}
			cleanupEmptyWarmupBrainDir(resolveStandbyStateRoot(s.spec.Env), created.SessionID)
		}
	}

	s.mu.Lock()
	if s.exitedFlag {
		s.mu.Unlock()
		return s.exitError()
	}
	s.state = standbySlotReady
	// Transfer ownership cleanly without closing s.warmLines here: readLoop is the
	// sole sender and only it closes warmLines on exit, while warmDone unblocks any
	// concurrent send immediately.
	s.warmLines = nil
	s.warmDoneOnce.Do(func() {
		if s.warmDone != nil {
			close(s.warmDone)
		}
	})
	s.mu.Unlock()
	return nil
}

func (s *agyACPStandbySlot) warmCall(ctx context.Context, warmCh <-chan []byte, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.nextID++
	wantID := strconv.FormatInt(s.nextID, 10)
	req := map[string]any{"jsonrpc": "2.0", "id": s.nextID, "method": method, "params": params}
	if err := json.NewEncoder(s.stdin).Encode(req); err != nil {
		return nil, fmt.Errorf("antigravity ACP standby %s write: %w", method, err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-warmCh:
			if !ok {
				return nil, fmt.Errorf("antigravity ACP standby %s: %w", method, s.exitError())
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
				Error  *agyACPRPCError `json:"error"`
			}
			if json.Unmarshal(line, &msg) != nil || msg.Method != "" {
				continue
			}
			if agyACPResponseID(msg.ID) != wantID {
				continue
			}
			if msg.Error != nil {
				return nil, fmt.Errorf("antigravity ACP standby %s: %w", method, msg.Error)
			}
			return msg.Result, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, fmt.Errorf("antigravity ACP standby %s timed out", method)
		}
	}
}

func parseInitSupportsSessionClose(result json.RawMessage) bool {
	if len(result) == 0 {
		return false
	}
	var env struct {
		AgentCapabilities   map[string]json.RawMessage `json:"agentCapabilities"`
		AgentCapabilitiesSn map[string]json.RawMessage `json:"agent_capabilities"`
	}
	if json.Unmarshal(result, &env) != nil {
		return false
	}
	caps := env.AgentCapabilities
	if len(caps) == 0 {
		caps = env.AgentCapabilitiesSn
	}
	if len(caps) == 0 {
		return false
	}
	for _, key := range []string{"sessionCapabilities", "session_capabilities"} {
		rawSC, ok := caps[key]
		if !ok || len(rawSC) == 0 {
			continue
		}
		var sc map[string]json.RawMessage
		if json.Unmarshal(rawSC, &sc) != nil {
			continue
		}
		if rawClose, hasClose := sc["close"]; hasClose {
			trimmed := strings.TrimSpace(string(rawClose))
			if trimmed != "" && trimmed != "null" && trimmed != "false" {
				return true
			}
		}
	}
	return false
}

func parseInitSupportsSystemPromptAppend(result json.RawMessage) bool {
	if len(result) == 0 {
		return false
	}
	var env struct {
		AgentCapabilities   map[string]json.RawMessage `json:"agentCapabilities"`
		AgentCapabilitiesSn map[string]json.RawMessage `json:"agent_capabilities"`
	}
	if json.Unmarshal(result, &env) != nil {
		return false
	}
	caps := env.AgentCapabilities
	if len(caps) == 0 {
		caps = env.AgentCapabilitiesSn
	}
	if len(caps) == 0 {
		return false
	}
	rawMeta, ok := caps["_meta"]
	if !ok || len(rawMeta) == 0 {
		return false
	}
	var meta struct {
		Antigravity struct {
			SystemPrompt struct {
				Append bool `json:"append"`
			} `json:"systemPrompt"`
		} `json:"antigravity"`
	}
	if json.Unmarshal(rawMeta, &meta) != nil {
		return false
	}
	return meta.Antigravity.SystemPrompt.Append
}

func cleanupEmptyWarmupBrainDir(stateRoot, sessionID string) {
	if stateRoot == "" || sessionID == "" || sessionID == "." || sessionID == ".." ||
		strings.ContainsAny(sessionID, "/\\") {
		return
	}
	brainBase := filepath.Clean(filepath.Join(stateRoot, "antigravity-cli", "brain"))
	target := filepath.Clean(filepath.Join(brainBase, sessionID))
	rel, err := filepath.Rel(brainBase, target)
	if err != nil || rel != sessionID {
		return
	}
	info, err := os.Lstat(target)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	if !dirTreeContainsOnlyEmptyDirs(target, 0) {
		return
	}
	_ = os.RemoveAll(target)
}

func dirTreeContainsOnlyEmptyDirs(dir string, depth int) bool {
	if depth > 8 {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			return false
		}
		if !dirTreeContainsOnlyEmptyDirs(filepath.Join(dir, entry.Name()), depth+1) {
			return false
		}
	}
	return true
}

// agyACPStandbyPool keeps at most 1 pre-warmed `agy acp` standby process per
// Agent up to `ttl`, with strict spec isolation.
type agyACPStandbyPool struct {
	mu             sync.Mutex
	ttl            time.Duration
	closed         bool
	gen            uint64
	slot           *agyACPStandbySlot
	ttlTimer       *time.Timer
	warmingCancel  context.CancelFunc
	warmingSpecKey string
	hits           uint64
	misses         uint64
	lastPoolKey    string
	nextWarmID     uint64
	activeWarms    map[uint64]chan struct{}
}

func newAgyACPStandbyPool(ttl time.Duration) *agyACPStandbyPool {
	if ttl <= 0 {
		ttl = defaultAgyWarmStandbyTTL
	}
	return &agyACPStandbyPool{
		ttl:         ttl,
		activeWarms: make(map[uint64]chan struct{}),
	}
}

func (p *agyACPStandbyPool) claim(spec agyACPStandbySpec) *agyACPStandbySlot {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed || p.slot == nil || p.slot.spec.Key != spec.Key || p.slot.isExited() {
		p.misses++
		p.mu.Unlock()
		return nil
	}
	slot := p.slot
	p.slot = nil
	if p.ttlTimer != nil {
		p.ttlTimer.Stop()
		p.ttlTimer = nil
	}
	p.hits++
	p.mu.Unlock()
	slog.Debug("antigravity ACP claimed warm standby", "pid", slot.pid(), "pool_key", spec.Key)
	return slot
}

func (p *agyACPStandbyPool) scheduleWarm(spec agyACPStandbySpec) {
	if p == nil || spec.Key == "" {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if p.slot != nil && p.slot.spec.Key == spec.Key && !p.slot.isExited() {
		if p.ttlTimer != nil {
			p.ttlTimer.Stop()
		}
		target := p.slot
		gen := p.gen
		p.ttlTimer = time.AfterFunc(p.ttl, func() { p.expire(gen, target) })
		p.mu.Unlock()
		return
	}
	if p.warmingCancel != nil && p.warmingSpecKey == spec.Key {
		p.mu.Unlock()
		return
	}
	p.gen++
	gen := p.gen
	oldSlot := p.slot
	p.slot = nil
	if p.ttlTimer != nil {
		p.ttlTimer.Stop()
		p.ttlTimer = nil
	}
	oldCancel := p.warmingCancel
	warmCtx, warmCancel := context.WithCancel(context.Background())
	p.warmingCancel = warmCancel
	p.warmingSpecKey = spec.Key
	p.lastPoolKey = spec.Key
	p.nextWarmID++
	warmID := p.nextWarmID
	warmDone := make(chan struct{})
	if p.activeWarms == nil {
		p.activeWarms = make(map[uint64]chan struct{})
	}
	p.activeWarms[warmID] = warmDone
	p.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	if oldSlot != nil {
		oldSlot.stop()
	}

	go p.runWarm(gen, warmID, warmDone, warmCtx, warmCancel, spec)
}

func (p *agyACPStandbyPool) runWarm(gen, warmID uint64, warmDone chan struct{}, warmCtx context.Context, warmCancel context.CancelFunc, spec agyACPStandbySpec) {
	defer func() {
		p.mu.Lock()
		delete(p.activeWarms, warmID)
		p.mu.Unlock()
		close(warmDone)
	}()
	defer warmCancel()
	if warmCtx.Err() != nil {
		p.clearWarmingIfCurrent(gen)
		return
	}

	slot, err := newAgyACPStandbySlot(spec, p.evictSlot)
	if err != nil {
		slog.Debug("antigravity ACP standby start failed", "error", err)
		p.clearWarmingIfCurrent(gen)
		return
	}
	if err := slot.warm(warmCtx); err != nil || warmCtx.Err() != nil {
		slot.stop()
		slog.Debug("antigravity ACP standby warmup aborted", "error", err)
		p.clearWarmingIfCurrent(gen)
		return
	}

	p.mu.Lock()
	if p.closed || p.gen != gen || slot.isExited() {
		if p.gen == gen {
			p.warmingCancel = nil
			p.warmingSpecKey = ""
		}
		p.mu.Unlock()
		slot.stop()
		return
	}
	p.warmingCancel = nil
	p.warmingSpecKey = ""
	p.slot = slot
	if p.ttlTimer != nil {
		p.ttlTimer.Stop()
	}
	p.ttlTimer = time.AfterFunc(p.ttl, func() { p.expire(gen, slot) })
	p.mu.Unlock()
	slog.Debug("antigravity ACP warm standby ready", "pid", slot.pid(), "pool_key", spec.Key, "ttl", p.ttl)
}

func (p *agyACPStandbyPool) clearWarmingIfCurrent(gen uint64) {
	p.mu.Lock()
	if p.gen == gen {
		p.warmingCancel = nil
		p.warmingSpecKey = ""
	}
	p.mu.Unlock()
}

func (p *agyACPStandbyPool) evictSlot(target *agyACPStandbySlot) {
	p.mu.Lock()
	if p.slot != target {
		p.mu.Unlock()
		return
	}
	p.slot = nil
	if p.ttlTimer != nil {
		p.ttlTimer.Stop()
		p.ttlTimer = nil
	}
	p.mu.Unlock()
}

func (p *agyACPStandbyPool) expire(gen uint64, target *agyACPStandbySlot) {
	p.mu.Lock()
	if p.slot != target || p.gen != gen {
		p.mu.Unlock()
		return
	}
	p.slot = nil
	p.ttlTimer = nil
	p.mu.Unlock()
	slog.Debug("antigravity ACP warm standby TTL expired", "pid", target.pid(), "pool_key", target.spec.Key)
	target.stop()
}

func (p *agyACPStandbyPool) drainWithClose(markClosed bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if markClosed {
		p.closed = true
	}
	p.gen++
	slot := p.slot
	p.slot = nil
	if p.ttlTimer != nil {
		p.ttlTimer.Stop()
		p.ttlTimer = nil
	}
	warmCancel := p.warmingCancel
	p.warmingCancel = nil
	p.warmingSpecKey = ""
	var waitWarms []chan struct{}
	for _, ch := range p.activeWarms {
		waitWarms = append(waitWarms, ch)
	}
	p.mu.Unlock()

	if warmCancel != nil {
		warmCancel()
	}
	if slot != nil {
		slot.stop()
	}
	for _, ch := range waitWarms {
		<-ch
	}
}

func (p *agyACPStandbyPool) drain() {
	p.drainWithClose(false)
}

func (p *agyACPStandbyPool) close() {
	p.drainWithClose(true)
}

func (p *agyACPStandbyPool) stats() core.WarmStandbyStats {
	if p == nil {
		return core.WarmStandbyStats{Enabled: false}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	stats := core.WarmStandbyStats{
		Enabled: true,
		PoolKey: p.lastPoolKey,
		Hits:    p.hits,
		Misses:  p.misses,
	}
	if p.slot != nil && !p.slot.isExited() {
		stats.StandbyProcesses = 1
		stats.StandbyPID = p.slot.pid()
		stats.PoolKey = p.slot.spec.Key
	}
	return stats
}
