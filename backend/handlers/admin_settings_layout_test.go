package handlers

import (
	"strings"
	"testing"
)

// unplacedSettingsSections are kept in the schema but deliberately not on the
// settings page: liveTV is the pre-live.sources single source (its sources list
// is shown as liveTV.sources).
var unplacedSettingsSections = map[string]bool{"liveTV": true}

func TestSettingsLayoutPlacesEveryVisibleSettingOnce(t *testing.T) {
	sections := map[string]map[string]interface{}{}
	for key, raw := range SettingsSchema {
		def, _ := raw.(map[string]interface{})
		if def == nil || def["hidden"] == true || unplacedSettingsSections[key] {
			continue
		}
		sections[key] = def
	}

	placedSection := map[string]string{}
	placedField := map[string]string{}
	placedChildren := map[string]string{}
	ids := map[string]bool{}
	for _, category := range SettingsLayout {
		if ids[category.ID] {
			t.Fatalf("duplicate category id %q", category.ID)
		}
		ids[category.ID] = true
		for _, panel := range category.Panels {
			if ids[panel.ID] {
				t.Fatalf("duplicate panel id %q", panel.ID)
			}
			ids[panel.ID] = true
			where := category.ID + "/" + panel.ID
			for _, item := range panel.Items {
				if item.Section != "" {
					if _, ok := sections[item.Section]; !ok {
						t.Fatalf("%s places unknown or hidden section %q", where, item.Section)
					}
					if prev, dup := placedSection[item.Section]; dup {
						t.Fatalf("section %q placed in %s and %s", item.Section, prev, where)
					}
					placedSection[item.Section] = where
					continue
				}
				if item.Children != "" {
					if _, ok := sections[item.Children]; !ok {
						t.Fatalf("%s shows children of unknown or hidden section %q", where, item.Children)
					}
					if prev, dup := placedChildren[item.Children]; dup {
						t.Fatalf("children of %q shown in %s and %s", item.Children, prev, where)
					}
					placedChildren[item.Children] = where
					continue
				}
				if len(item.Fields) == 0 {
					t.Fatalf("%s has an empty item", where)
				}
				for _, path := range item.Fields {
					sectionKey, fieldKey, ok := strings.Cut(path, ".")
					def := sections[sectionKey]
					fields, _ := def["fields"].(map[string]interface{})
					field, _ := fields[fieldKey].(map[string]interface{})
					if !ok || field == nil || field["hidden"] == true || field["unused"] == true {
						t.Fatalf("%s places unknown or hidden field %q", where, path)
					}
					if prev, dup := placedField[path]; dup {
						t.Fatalf("field %q placed in %s and %s", path, prev, where)
					}
					placedField[path] = where
				}
			}
		}
	}

	// A section shown whole also shows its group-less child sections.
	coveredBy := func(key string) bool {
		if _, ok := placedSection[key]; ok {
			return true
		}
		def := sections[key]
		parent, _ := def["parent"].(string)
		_, hasGroup := def["group"]
		_, parentPlaced := placedSection[parent]
		_, childrenPlaced := placedChildren[parent]
		parentPlaced = parentPlaced || childrenPlaced
		return parent != "" && !hasGroup && parentPlaced
	}
	for key, def := range sections {
		if coveredBy(key) {
			continue
		}
		if def["is_array"] == true || def["custom"] == true {
			t.Errorf("section %q is not on the settings page", key)
			continue
		}
		fields, _ := def["fields"].(map[string]interface{})
		for fieldKey, raw := range fields {
			field, _ := raw.(map[string]interface{})
			if field == nil || field["hidden"] == true || field["unused"] == true {
				continue
			}
			path := key + "." + fieldKey
			if _, ok := placedField[path]; !ok {
				t.Errorf("setting %q is not on the settings page", path)
			}
		}
		if _, partly := placedSection[key]; !partly && len(fields) == 0 {
			t.Errorf("section %q is not on the settings page", key)
		}
	}
	for key, where := range placedChildren {
		if prev, whole := placedSection[key]; whole {
			t.Errorf("children of %q shown in %s but the section is also shown whole in %s", key, where, prev)
		}
	}
	for path := range placedField {
		sectionKey, _, _ := strings.Cut(path, ".")
		if _, whole := placedSection[sectionKey]; whole {
			t.Errorf("field %q is placed on its own but its section %q is also shown whole", path, sectionKey)
		}
	}
}
