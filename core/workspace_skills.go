package core

import (
	"context"
	"log/slog"
	"time"
)

// skillsForAgent takes a fresh catalog or directory snapshot. Registries are request-local:
// changing a work directory or rebinding a channel cannot leave stale skill
// contents in another channel's cache. No model session is started here.
func (e *Engine) skillsForAgent(agent Agent) *SkillRegistry {
	return e.skillsForAgentWithEnv(agent, nil)
}

func (e *Engine) skillsForAgentWithEnv(agent Agent, envVars []string) *SkillRegistry {
	registry, err := e.loadSkillsForAgentWithEnv(agent, envVars)
	if err != nil {
		slog.Warn("skill: load agent catalog", "agent", agent.Name(), "error", err)
		return NewSkillRegistry()
	}
	return registry
}

func (e *Engine) loadSkillsForAgent(agent Agent) (*SkillRegistry, error) {
	return e.loadSkillsForAgentWithEnv(agent, nil)
}

func (e *Engine) loadSkillsForAgentWithEnv(agent Agent, envVars []string) (*SkillRegistry, error) {
	if provider, ok := agent.(SessionEnvSkillCatalogProvider); ok {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		skills, err := provider.ListSkillsWithEnv(ctx, envVars)
		if err != nil {
			return nil, err
		}
		registry := NewSkillRegistry()
		registry.SetSkills(skills)
		return registry, nil
	}
	if provider, ok := agent.(SkillCatalogProvider); ok {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		var skills []*Skill
		var err error
		if inj, ok := agent.(SessionEnvInjector); ok && envVars != nil {
			mu := e.agentSpawnMutex(agent)
			mu.Lock()
			inj.SetSessionEnv(envVars)
			skills, err = provider.ListSkills(ctx)
			mu.Unlock()
		} else {
			skills, err = provider.ListSkills(ctx)
		}
		if err != nil {
			return nil, err
		}
		registry := NewSkillRegistry()
		registry.SetSkills(skills)
		return registry, nil
	}
	if sp, ok := agent.(SessionEnvSkillProvider); ok {
		registry := NewSkillRegistry()
		registry.SetDirs(sp.SkillDirsWithEnv(envVars))
		return registry, nil
	}
	if sp, ok := agent.(SkillProvider); ok {
		var dirs []string
		if inj, ok := agent.(SessionEnvInjector); ok && envVars != nil {
			mu := e.agentSpawnMutex(agent)
			mu.Lock()
			inj.SetSessionEnv(envVars)
			dirs = sp.SkillDirs()
			mu.Unlock()
		} else {
			dirs = sp.SkillDirs()
		}
		registry := NewSkillRegistry()
		registry.SetDirs(dirs)
		return registry, nil
	}
	if agent == e.agent {
		return e.skills, nil
	}
	return NewSkillRegistry(), nil
}

func (e *Engine) skillsForMessage(p Platform, msg *Message) (*SkillRegistry, error) {
	agent, sessions, _, _, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		return nil, err
	}
	var sessionKey string
	var msgEnv map[string]string
	if msg != nil {
		sessionKey = msg.SessionKey
		msgEnv = msg.SessionEnv
	}
	envVars := sessionEnvForMessage(sessions, sessionKey, msgEnv)
	return e.loadSkillsForAgentWithEnv(agent, envVars)
}

func (e *Engine) skillsCardForSession(sessionKey string) *Card {
	p := e.platformForName(extractPlatformName(sessionKey))
	registry, err := e.skillsForMessage(p, &Message{SessionKey: sessionKey, Platform: p.Name()})
	if err != nil {
		return e.simpleCard(e.i18n.T(MsgCardTitleSkills), "purple", e.i18n.Tf(MsgWsResolutionError, err))
	}
	return e.renderSkillsCard(registry)
}
