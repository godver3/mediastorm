package handlers

import (
	"strings"
	"testing"
)

func TestBasicSettingPathsExistInSchema(t *testing.T) {
	for _, path := range basicSettingPaths {
		if _, isSection := SettingsSchema[path]; !isSection && lookupSchemaField(SettingsSchema, path) == nil {
			t.Errorf("basic setting %q is not in the settings schema", path)
		}
	}
}

func TestSettingsLevelDefaultsToAdvanced(t *testing.T) {
	cases := map[string]bool{
		"streaming.serviceMode":             false,
		"filtering.maxResolution":           false,
		"homeShelves.shelves.listUrl":       false, // inherited from homeShelves.shelves
		"live.sources.playlistUrl":          false,
		"streaming.indexerTimeoutSec":       true,
		"playback.thumbnails.seekrApiKey":   true,
		"filtering.debrid.maxResolution":    true,
		"usenetEngines.pollIntervalSeconds": true,
	}
	for path, wantAdvanced := range cases {
		def := lookupSchemaField(SettingsSchema, path)
		if def == nil {
			t.Fatalf("%q missing from schema", path)
		}
		if got := def["advanced"] == true; got != wantAdvanced {
			t.Errorf("%q advanced = %v, want %v", path, got, wantAdvanced)
		}
		if isBasicSettingPath(path) == wantAdvanced {
			t.Errorf("%q isBasicSettingPath disagrees with schema flag", path)
		}
	}
	for _, section := range []string{"ranking", "transmux", "usenetPool", "animeFiltering"} {
		if def, _ := SettingsSchema[section].(map[string]interface{}); def["advanced"] != true {
			t.Errorf("section %q should be advanced", section)
		}
	}
	for _, section := range []string{"indexers", "homeShelves", "homeShelves.shelves", "live"} {
		if def, _ := SettingsSchema[section].(map[string]interface{}); def["advanced"] == true {
			t.Errorf("section %q should stay basic", section)
		}
	}
}

// lookupSchemaField finds a field by schema path, trying the longest dotted key
// first at each level so flat keys like "config.webdavPathPrefix" resolve.
func lookupSchemaField(schema map[string]interface{}, path string) map[string]interface{} {
	var fields map[string]interface{} = schema
	parts := splitPath(path)
	for i := 0; i < len(parts); {
		found := false
		for j := len(parts); j > i; j-- {
			key := joinPath(parts[i:j])
			def, ok := fields[key].(map[string]interface{})
			if !ok {
				continue
			}
			if j == len(parts) {
				if i == 0 {
					return nil // section, not a field
				}
				return def
			}
			fields, _ = def["fields"].(map[string]interface{})
			i, found = j, true
			break
		}
		if !found {
			return nil
		}
	}
	return nil
}

func splitPath(path string) []string { return strings.Split(path, ".") }
func joinPath(parts []string) string { return strings.Join(parts, ".") }
