package main

import (
	"fmt"
	"log/slog"

	"github.com/chenhg5/cc-connect/config"
	"github.com/chenhg5/cc-connect/core"
)

func startBridge(cfg *config.Config, engines []*core.Engine) (*core.BridgeServer, error) {
	if !cfg.Bridge.IsEnabled() {
		return nil, nil
	}

	bridge := cfg.Bridge
	newServer := core.NewBridgeServer
	if bridge.Insecure != nil && *bridge.Insecure {
		newServer = core.NewBridgeServerInsecure
	}
	server := newServer(bridge.Port, bridge.Token, bridge.Path, bridge.CORSOrigins)
	if server == nil {
		return nil, fmt.Errorf("bridge: token is required (or set insecure=true for local development)")
	}

	for _, engine := range engines {
		name := engine.ProjectName()
		platform := server.NewPlatform(name)
		server.RegisterEngine(name, engine, platform)
		engine.AddPlatform(platform)
	}
	if err := server.Start(); err != nil {
		for _, project := range cfg.Projects {
			if len(project.Platforms) == 0 {
				return nil, fmt.Errorf("bridge is required for project %q: %w", project.Name, err)
			}
		}
		logBridgeStartError(err)
	}
	return server, nil
}

func logBridgeStartError(err error) {
	if core.IsAddrInUseError(err) {
		slog.Error("bridge: failed to start server", "startup_cause", "bridge_addr_in_use", "error", err)
		return
	}
	slog.Error("bridge: failed to start server", "error", err)
}
