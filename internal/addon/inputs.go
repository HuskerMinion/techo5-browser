package addon

import (
	"log/slog"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// Bluetooth keyboards and mice TECHO5 lends with the screen reach Chromium through vinput, which
// passes them to cage's virtual keyboard and pointer (cage can't find them itself: no udev).

// inputPaths is the lent nodes' paths.
func inputPaths(in []addonapi.PanelInput) []string {
	p := make([]string, 0, len(in))
	for _, i := range in {
		if i.Path != "" {
			p = append(p, i.Path)
		}
	}
	return p
}

// SetInputs takes the lent devices TECHO5 sent with panel.input; vinput starts again with them while
// the browser runs.
func (a *App) SetInputs(in []addonapi.PanelInput) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.running {
		return
	}
	a.inputs = inputPaths(in)
	if a.page != nil {
		a.startInputsLocked()
	}
}

// startInputsLocked (re)starts vinput on the lent devices. a.mu is held.
func (a *App) startInputsLocked() {
	a.closeInputsLocked()
	if a.Inputs == nil || len(a.inputs) == 0 {
		return
	}
	w, err := a.Inputs(a.inputs)
	if err != nil {
		slog.Warn("browser: lent keyboards can't be used", "err", err)
		return
	}
	a.vin = w
}

// closeInputsLocked stops vinput. a.mu is held.
func (a *App) closeInputsLocked() {
	if a.vin != nil {
		a.vin.Close()
		a.vin = nil
	}
}
