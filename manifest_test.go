package main

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/HuskerMinion/techo5-browser/internal/addon"
	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// addon.json passes TECHO5's own checks of commands, settings and entities, and declares what the
// code answers.
func TestManifest(t *testing.T) {
	b, err := os.ReadFile("addon.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		ID           string
		Capabilities []string
		Commands     []addonapi.Command
		Settings     addonapi.Settings
		Entities     []addonapi.Entity
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if err := addonapi.ValidCommands(m.Commands); err != nil {
		t.Error(err)
	}
	if err := m.Settings.Valid(); err != nil {
		t.Error(err)
	}
	if err := addonapi.ValidEntities(m.Entities); err != nil {
		t.Error(err)
	}
	names := addonapi.CommandNames(m.Commands)
	for _, c := range []string{addon.CmdYouTube, addon.CmdOpen, addon.CmdBack, addon.CmdClose} {
		if !slices.Contains(names, c) {
			t.Errorf("command %s not declared", c)
		}
	}
	for i := 1; i <= addon.MaxPages; i++ {
		for _, k := range []string{addon.PageNameKey(i), addon.PageURLKey(i)} {
			if _, ok := m.Settings.Field(k); !ok {
				t.Errorf("setting %s not declared", k)
			}
		}
	}
	for _, e := range []string{addon.EntityShowing, addon.EntityPage} {
		if _, ok := addonapi.FindEntity(m.Entities, e); !ok {
			t.Errorf("entity %s not declared", e)
		}
	}
	// As TECHO5's catalog checks it: each declaration with its capability, and only with it.
	has := func(c string) bool { return slices.Contains(m.Capabilities, c) }
	if has(addonapi.CapCommands) != (len(m.Commands) > 0) || has(addonapi.CapSettings) != (len(m.Settings.Fields) > 0) ||
		has(addonapi.CapEntities) != (len(m.Entities) > 0) {
		t.Error("commands, settings and entities each go with the capability of that name, and only with it")
	}
	for _, c := range []string{"commands", "settings", "entities", "screen", "panel", addonapi.CapVideoStream} {
		if !slices.Contains(m.Capabilities, c) {
			t.Errorf("capability %s missing", c)
		}
	}
	// video.stream runs by suspending the DRM panel lease via seat.sock, so panel must be declared too;
	// the catalog listing pairs it with addonapi.LevelVideoStream1 ("videostream1") in requires.
	if has(addonapi.CapVideoStream) && !has(addonapi.CapPanel) {
		t.Errorf("capability %s requires %s", addonapi.CapVideoStream, addonapi.CapPanel)
	}
	if addonapi.LevelVideoStream1 != "videostream1" {
		t.Errorf("unexpected videostream level %q", addonapi.LevelVideoStream1)
	}
	for _, c := range m.Capabilities {
		if !slices.Contains(addonapi.Capabilities, c) {
			t.Errorf("capability %s is not one TECHO5 knows", c)
		}
	}
}
