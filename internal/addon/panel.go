package addon

import "github.com/HuskerMinion/techo5/echod/pkg/addonapi"

// TECHO5's panel handoff (the "panel" capability, API level panel1, TECHO5 v1.6.59): the whole
// display lent to the add-on, its touches and keys, and a sound socket.
type (
	Lease      = addonapi.PanelLease
	PanelState = addonapi.PanelState
	PanelTouch = addonapi.PanelTouch
	PanelKey   = addonapi.PanelKey
)
