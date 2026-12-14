package knowledge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// The user-level config file, and the two accessors everything else goes
// through.
//
// This file exists because there are exactly two settings in it so far and
// they are both decisions about where data is sent -- the trusted hub, and the
// embedding model -- held at the user level for the same reason: a repository
// must not be able to choose either (see GetHubURL and
// ResolveEmbedModelForWrite, which both accept an aiDir only so they can
// REPORT what a repository suggests). Sharing the accessors keeps that
// property in one place to get right. It also puts it in one place to get
// wrong, which is the risk taken knowingly here: neither accessor resolves a
// path, both take the file they are told to read, and the decision about WHICH
// file is a source of truth stays with each caller.

// UserConfigPath returns the user-level kg config file. Honours KG_HOME the
// same way the personal store does (see personalDir in the kg package, which
// resolves the same base directory for the store itself).
func UserConfigPath() (string, error) {
	if dir := os.Getenv("KG_HOME"); dir != "" {
		return filepath.Join(dir, "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("determine home directory (set KG_HOME to override): %w", err)
	}
	return filepath.Join(home, ".kg", "config.json"), nil
}

// readConfigKey reads one string key from a JSON config file, treating a
// missing file or a missing key as "" rather than an error.
//
// A present-but-wrong-typed value IS an error. Silently ignoring
// {"embedModel": 3} would land the user in the "no model configured" error
// while they are looking at a config file that appears to set one.
func readConfigKey(path, key string) (string, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read config %s: %w", path, err)
	}

	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil {
		return "", fmt.Errorf("parse config %s: %w", path, err)
	}
	raw, ok := config[key]
	if !ok {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("parse config %s: %q must be a string: %w", path, key, err)
	}
	return value, nil
}

// setUserConfigKey writes one key into the user-level config, preserving every
// other key in the file.
//
// Read-modify-write, not a fresh object: the file holds the trusted hub as
// well, and SetMeta's history in this repo is a reminder of what a full-row
// replace does to a field its caller did not know about.
func setUserConfigKey(key, value string) (string, error) {
	path, err := UserConfigPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", fmt.Errorf("create config directory: %w", err)
	}

	config := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &config); err != nil {
			return "", fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("read %s: %w", path, err)
	}

	config[key] = value
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode config: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}
