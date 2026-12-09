//go:build android

package core

import (
	"github.com/czz/movian-go/internal/arch"
	propcore "github.com/czz/movian-go/internal/prop"
)

// tvEmptyGuidePage — empty provider: offer the input's own setup
// (e.g. the OEM DVB-T scan) through a plain directory row.
func tvEmptyGuidePage(bs *BackendSystem, propRoot *propcore.Prop) error {
	pm := bs.propManager
	arch.AndroidTvSetVideoRect(0, 0, 0, 0)
	model := pm.CreateEx(propRoot, "model", nil, false, false)
	pm.SetStringEx(pm.CreateEx(model, "type", nil, false, false),
		nil, "directory", propcore.StringUTF8)
	meta := pm.CreateEx(model, "metadata", nil, false, false)
	pm.SetStringEx(pm.CreateEx(meta, "title", nil, false, false),
		nil, "Live TV", propcore.StringUTF8)
	nodes := pm.CreateEx(model, "nodes", nil, false, false)
	pm.SetIntEx(pm.CreateEx(model, "loading", nil, false, false),
		nil, 0)
	item := pm.CreateEx(nil, "", nil, false, false)
	pm.SetStringEx(pm.CreateEx(item, "type", nil, false, false),
		nil, "androidapp", propcore.StringUTF8)
	im := pm.CreateEx(item, "metadata", nil, false, false)
	pm.SetStringEx(pm.CreateEx(im, "title", nil, false, false),
		nil, "Set up TV channels…", propcore.StringUTF8)
	pm.SetStringEx(pm.CreateEx(im, "icon", nil, false, false),
		nil, "skin://icons/ic_tv_48px.svg", propcore.StringUTF8)
	es := pm.CreateEx(item, "eventSink", nil, false, false)
	es.Subscribe(func(o any, et propcore.EventType, args ...any) {
		if et != propcore.EventExtEvent {
			return
		}
		for _, in := range bs.tvLoadInputs() {
			if in.Setup {
				arch.AndroidTvSetup(in.ID)
				return
			}
		}
	}, nil, propcore.SubNoInitialUpdate)
	pm.SetParentEx(item, nodes, nil, "")
	return nil
}
