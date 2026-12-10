package config

import "testing"

func TestToNNTPProvidersKeepsOrderAndBackup(t *testing.T) {
	got := ToNNTPProviders([]UsenetSettings{
		{Host: "a", Enabled: true},
		{Host: "off", Enabled: false},
		{Host: "  ", Enabled: true},
		{Host: "b", Enabled: true, Backup: true},
		{Host: "c", Enabled: true},
	})
	if len(got) != 3 || got[0].Host != "a" || got[1].Host != "b" || got[2].Host != "c" {
		t.Fatalf("unexpected order: %+v", got)
	}
	if got[0].IsBackupProvider || !got[1].IsBackupProvider || got[2].IsBackupProvider {
		t.Fatalf("backup flags wrong: %+v", got)
	}
}

func TestToNNTPProvidersAllBackupBecomePrimary(t *testing.T) {
	got := ToNNTPProviders([]UsenetSettings{
		{Host: "a", Enabled: true, Backup: true},
		{Host: "b", Enabled: true, Backup: true},
	})
	for _, p := range got {
		if p.IsBackupProvider {
			t.Fatalf("expected all-backup list to fall back to primaries: %+v", got)
		}
	}
}
