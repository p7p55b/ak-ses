package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

const configFileName = "config.json"

// AgentConfig permet de configurer un binaire signe unique sans le recompiler.
type AgentConfig struct {
	Server         string `json:"server,omitempty"`
	ID             string `json:"id,omitempty"`
	FPS            int    `json:"fps,omitempty"`
	Quality        int    `json:"quality,omitempty"`
	RequireConsent bool   `json:"require_consent,omitempty"`
	AutoUpdate     *bool  `json:"auto_update,omitempty"`
}

func loadAgentConfig() AgentConfig {
	var candidates []string

	if exePath, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
			exePath = resolved
		}
		candidates = append(candidates, filepath.Join(filepath.Dir(exePath), configFileName))
	}

	if installExe, err := getPerUserInstallPath(); err == nil {
		installCfg := filepath.Join(filepath.Dir(installExe), configFileName)
		if len(candidates) == 0 || !strings.EqualFold(candidates[0], installCfg) {
			candidates = append(candidates, installCfg)
		}
	}

	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var cfg AgentConfig
		if err := json.Unmarshal(data, &cfg); err == nil {
			return cfg
		}
	}
	return AgentConfig{}
}

func saveAgentConfig(dir string, cfg AgentConfig) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, configFileName), append(data, '\n'), 0644)
}
