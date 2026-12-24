package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

type appSettings struct {
	Role               string `json:"role"`
	AdapterAlias       string `json:"adapter_alias"`
	Peer               string `json:"peer"`
	Port               int    `json:"port"`
	Code               string `json:"code"`
	Destination        string `json:"destination"`
	Discovery          bool   `json:"discovery"`
	AutoStartReceiver  bool   `json:"auto_start_receiver"`
	BufferMB           int    `json:"buffer_mb"`
	OpenFolderWhenDone bool   `json:"open_folder_when_done"`
}

func defaultSettings() appSettings {
	home, _ := os.UserHomeDir()
	return appSettings{
		Role:        "A",
		Peer:        peerIPs["A"],
		Port:        defaultPort,
		Destination: filepath.Join(home, "Downloads", "LanLink-Incoming"),
		Discovery:   true,
		BufferMB:    4,
	}
}

func settingsDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "LanLink")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".lanlink")
}

func settingsPath() string {
	return filepath.Join(settingsDir(), "settings.json")
}

func loadSettings() appSettings {
	settings := defaultSettings()
	data, err := os.ReadFile(settingsPath())
	if err != nil {
		return settings
	}
	var loaded appSettings
	if err := json.Unmarshal(data, &loaded); err != nil {
		return settings
	}
	if loaded.Role == "A" || loaded.Role == "B" {
		settings.Role = loaded.Role
	}
	settings.AdapterAlias = loaded.AdapterAlias
	if loaded.Peer != "" {
		settings.Peer = loaded.Peer
	}
	if loaded.Port >= 1024 && loaded.Port <= 65535 {
		settings.Port = loaded.Port
	}
	settings.Code = loaded.Code
	if loaded.Destination != "" {
		settings.Destination = loaded.Destination
	}
	settings.Discovery = loaded.Discovery
	settings.AutoStartReceiver = loaded.AutoStartReceiver
	if loaded.BufferMB >= 1 && loaded.BufferMB <= 64 {
		settings.BufferMB = loaded.BufferMB
	}
	settings.OpenFolderWhenDone = loaded.OpenFolderWhenDone
	return settings
}

func saveSettings(settings appSettings) error {
	if err := os.MkdirAll(settingsDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	tmp := settingsPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, settingsPath())
}
