package prop

import (
	"slices"
	"sync"
)

// C: src/prop/prop_window.c — prop_window_node_t
type propWindowNode struct {
	in  *Prop
	out *Prop
}

// C: prop_window_t (prop_window.h). Go serializes its callback with one mutex;
// clear resets count so replacement rows can refill the window.
type propWindow struct {
	srcsub    *Subscription
	dst       *Prop
	winStart  int
	winLength int
	queue     []*propWindowNode // C: TAILQ (insertion order)
	count     int
	pm        *PropManager
	mu        sync.Mutex
	destroyed bool
}

// C: PROP_WINDOW_TAKE_DST_OWNERSHIP (prop_window.h)
const PropWindowTakeDstOwnership = 0x1

// clear — C: pw_clear (prop_window.c:70)
func (pw *propWindow) clear() {
	queue := pw.queue
	pw.queue = nil
	// Unlike C, reset count so rows after SetVoid can refill the window.
	pw.count = 0
	for _, pwn := range queue {
		pw.pm.TagClear(pwn.in, pw)
		if pwn.out != nil {
			pw.pm.Destroy0(pwn.out)
			pwn.out = nil
		}
	}
}

// addChild — C: add_child (prop_window.c:88)
func (pw *propWindow) addChild(p *Prop, before *Prop) {
	pwn := &propWindowNode{in: p}
	if before == nil {
		pos := pw.count
		pw.count++
		pw.queue = append(pw.queue, pwn)
		pw.pm.TagSet(p, pw, pwn)
		if pos >= pw.winStart && pos < pw.winStart+pw.winLength {
			pw.createOutput(pwn)
		}
		return
	}

	insertAt := len(pw.queue)
	for i, queued := range pw.queue {
		if queued.in == before {
			insertAt = i
			break
		}
	}
	pw.queue = slices.Insert(pw.queue, insertAt, pwn)
	pw.count++
	pw.pm.TagSet(p, pw, pwn)
	pw.syncWindow()
}

func (pw *propWindow) createOutput(pwn *propWindowNode) {
	pwn.out = pw.pm.CreateRootEx("", true)
	if pw.pm.linkProxySource(pwn.in, pwn.out) != 0 {
		pw.pm.Destroy0(pwn.out)
		pwn.out = nil
		return
	}
	pw.pm.SetParentEx(pwn.out, pw.dst, nil, "")
}

// syncWindow projects exactly the current queue slice into dst in queue order.
func (pw *propWindow) syncWindow() {
	end := pw.winStart + pw.winLength
	for i, pwn := range pw.queue {
		visible := i >= pw.winStart && i < end
		if !visible && pwn.out != nil {
			pw.pm.Destroy0(pwn.out)
			pwn.out = nil
		}
		if visible && pwn.out == nil {
			pw.createOutput(pwn)
		}
	}
	var before *Prop
	for i := len(pw.queue) - 1; i >= pw.winStart; i-- {
		if i >= end {
			continue
		}
		if out := pw.queue[i].out; out != nil {
			pw.pm.SetParentEx(out, pw.dst, before, "")
			before = out
		}
	}
}

// delChild — C: del_child (prop_window.c:127)
func (pw *propWindow) delChild(pwn *propWindowNode) {
	for i, n := range pw.queue {
		if n == pwn {
			pw.queue = slices.Delete(pw.queue, i, i+1)
			break
		}
	}
	if pwn.out != nil {
		pw.pm.Destroy0(pwn.out)
		pwn.out = nil
	}
}

// srcCb — C: src_cb (prop_window.c:139)
func (pw *propWindow) srcCb(opaque any, event EventType, args ...any) {
	malformed := false
	pw.mu.Lock()
	defer func() {
		pw.mu.Unlock()
		if malformed {
			pw.logMalformedEvent(event)
		}
	}()
	if pw.destroyed {
		return
	}
	childArg := func() (*Prop, bool) {
		if len(args) == 0 {
			return nil, false
		}
		p, ok := args[0].(*Prop)
		return p, ok && p != nil
	}
	switch event {
	case EventAddChild:
		if p, ok := childArg(); ok {
			pw.addChild(p, nil)
		} else {
			malformed = true
		}

	case EventAddChildVector, EventAddChildVectorDirect:
		validVector := false
		for _, arg := range args {
			switch arg.(type) {
			case []*Prop, *PropVec:
				validVector = true
			}
		}
		if !validVector {
			malformed = true
			return
		}
		for _, p := range vecProps(args) {
			if p == nil {
				malformed = true
				continue
			}
			pw.addChild(p, nil)
		}

	case EventAddChildBefore:
		if len(args) < 3 {
			malformed = true
			return
		}
		p, pOK := args[0].(*Prop)
		before, beforeOK := args[2].(*Prop)
		if !pOK || p == nil || !beforeOK || before == nil {
			malformed = true
			return
		}
		pw.addChild(p, before)

	case EventAddChildVectorBefore:
		if len(args) < 3 {
			malformed = true
			return
		}
		before, ok := args[len(args)-2].(*Prop)
		if !ok || before == nil {
			malformed = true
			return
		}
		var vectorArgs []any
		for _, arg := range args[:len(args)-2] {
			switch arg.(type) {
			case []*Prop, *PropVec:
				vectorArgs = args[:len(args)-2]
			}
		}
		if vectorArgs == nil {
			malformed = true
			return
		}
		for _, p := range vecProps(vectorArgs) {
			if p == nil {
				malformed = true
				continue
			}
			pw.addChild(p, before)
		}

	case EventMoveChild:
		// C: move_child() is an empty stub — nothing happens.
		// (prop_window.c:115-121 is deliberately unimplemented)

	case EventSetDir:
		// C: no-op

	case EventDelChild:
		if p, ok := childArg(); ok {
			if pwn, ok := pw.pm.TagClear(p, pw).(*propWindowNode); ok {
				pw.delChild(pwn)
			}
		} else {
			malformed = true
		}

	case EventSetVoid:
		pw.clear()

	case EventHaveMoreChildsYes, EventHaveMoreChildsNo,
		EventWantMoreChilds, EventSelectChild:
		// C: no-ops

	default:
		malformed = true
	}
}

func (pw *propWindow) logMalformedEvent(event EventType) {
	if pw.pm.logCallback != nil {
		pw.pm.logCallback("prop_window ignored malformed or unsupported event %d", event)
	}
}

// PropWindowCreate — C: prop_window_create (prop_window.c:197)
func (pm *PropManager) PropWindowCreate(dst, src *Prop, start, length uint, flags int) *propWindow {
	pw := &propWindow{pm: pm, winStart: int(start), winLength: int(length)}

	if flags&PropWindowTakeDstOwnership != 0 {
		pw.dst = dst
	} else {
		pw.dst = pm.XrefAddref(dst)
	}

	// C: PROP_SUB_INTERNAL | PROP_SUB_DONTLOCK (prop_window.c:213)
	pw.srcsub = pm.Subscribe(src, pw.srcCb, pw, SubFlagInternal|SubFlagDontLock)
	return pw
}

// Destroy — C: prop_window_destroy (prop_window.c:226)
func (pw *propWindow) Destroy() {
	pw.mu.Lock()
	if pw.destroyed {
		pw.mu.Unlock()
		return
	}
	pw.destroyed = true
	pw.clear()
	pw.mu.Unlock()

	pw.pm.Unsubscribe(pw.srcsub)
	pw.pm.Destroy0(pw.dst)
}
