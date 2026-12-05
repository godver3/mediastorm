package handlers

import "testing"

func TestPageHiddenSettingsExistAndAreHidden(t *testing.T) {
	basic := make(map[string]bool, len(basicSettingPaths))
	for _, path := range basicSettingPaths {
		basic[path] = true
	}
	for _, entry := range pageHiddenSettings {
		path := entry[0] + "." + entry[1]
		sectionDef, _ := SettingsSchema[entry[0]].(map[string]interface{})
		fields, _ := sectionDef["fields"].(map[string]interface{})
		def, ok := fields[entry[1]].(map[string]interface{})
		if !ok {
			t.Errorf("%s: no such schema field", path)
			continue
		}
		if def["unused"] != true {
			t.Errorf("%s: not marked unused", path)
		}
		if def["hidden"] == true {
			t.Errorf("%s: marked hidden, which drops it from the settings API", path)
		}
		if basic[path] {
			t.Errorf("%s: also in basicSettingPaths", path)
		}
		for _, category := range SettingsLayout {
			for _, panel := range category.Panels {
				for _, item := range panel.Items {
					for _, field := range item.Fields {
						if field == path {
							t.Errorf("%s: still in the layout", path)
						}
					}
				}
			}
		}
	}
}
