package config

import (
	"errors"
	"io/fs"
	"os"
)

// Load reads settings.json from disk or creates defaults if missing.
func (m *Manager) loadUncached() (Settings, error) {
	ld := &settingsLoad{m: m}

	if ld.m.path == "" {
		return Settings{}, errors.New("config path not set")
	}

	if _, err := os.Stat(ld.m.path); errors.Is(err, fs.ErrNotExist) {
		// create with defaults
		defaults := DefaultSettings()
		if err := ld.m.Save(defaults); err != nil {
			return Settings{}, err
		}
		return defaults, nil
	}

	ld.f, ld.err = os.Open(ld.m.path)

	if ld.err != nil {
		return Settings{}, ld.err
	}

	defer ld.f.Close()
	if ld.migrateRawSettings() {
		return ld.ret0, ld.ret1
	}
	if ld.backfillDisplayAndPlayback() {
		return ld.ret0, ld.ret1
	}
	if ld.backfillServiceDefaults() {
		return ld.ret0, ld.ret1
	}
	return ld.ret0, ld.ret1
}

// settingsLoad carries what the phases of loadUncached share.
type settingsLoad struct {
	m    *Manager
	f    *os.File
	err  error
	raw  map[string]interface{}
	s    Settings
	ret0 Settings
	ret1 error
}
