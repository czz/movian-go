package mgpp

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/czz/movian-go/internal/event"
	prop "github.com/czz/movian-go/internal/prop"
)

// mgppHandleBinarySub handles subscribe command in binary mode
func mgppHandleBinarySub(mgpp *Mgpp, data []byte) error {
	if len(data) < 10 {
		return fmt.Errorf("subscribe data too short")
	}

	id := binary.LittleEndian.Uint32(data[0:4])
	propRef := int(binary.LittleEndian.Uint32(data[4:8]))
	flags := binary.LittleEndian.Uint16(data[8:10])

	// Parse name vector from data[10:]
	nameVec, err := decodeStringVector(data[10:])
	if err != nil {
		return err
	}

	return mgppCmdSub(mgpp, id, propRef, "", flags, nameVec, mgppSubBinary)
}

// mgppHandleBinaryUnsub handles unsubscribe command in binary mode
func mgppHandleBinaryUnsub(mgpp *Mgpp, data []byte) error {
	if len(data) != 4 {
		return fmt.Errorf("unsubscribe data must be 4 bytes")
	}

	id := binary.LittleEndian.Uint32(data[0:4])
	return mgppCmdUnsub(mgpp, id)
}

// mgppHandleBinarySet handles the C STPP_CMD_SET layout:
// [propRef(4), nameVector, setType(1), payload...].
func mgppHandleBinarySet(mgpp *Mgpp, data []byte) error {
	propPtr, rest, err := mgppDecodePropRef(mgpp, data)
	if err != nil {
		return err
	}
	if len(rest) < 1 {
		return fmt.Errorf("set data too short")
	}

	setType := rest[0]
	payload := rest[1:]
	switch setType {
	case MGPPSetInt:
		if len(payload) != 4 {
			return fmt.Errorf("set int requires 4 bytes")
		}
		val := int32(binary.LittleEndian.Uint32(payload))
		mgpp.pm.SetIntEx(propPtr, nil, int(val))

	case MGPPSetFloat:
		if len(payload) != 4 {
			return fmt.Errorf("set float requires 4 bytes")
		}
		val := binary.LittleEndian.Uint32(payload)
		mgpp.pm.SetFloatEx(propPtr, nil, math.Float32frombits(val))

	case MGPPSetString:
		if len(payload) < 1 {
			return fmt.Errorf("set string requires at least 1 byte for strtype")
		}
		strType := int(payload[0])
		strVal := string(payload[1:])
		mgpp.pm.SetStringEx(propPtr, nil, strVal, prop.StringType(strType))

	case MGPPSetVoid:
		mgpp.pm.SetVoidEx(propPtr, nil)

	case MGPPToggleInt:
		mgpp.pm.ToggleInt(propPtr)

	default:
		return fmt.Errorf("unknown set type: %d", setType)
	}

	return nil
}

// mgppHandleBinaryEvent handles the C STPP_CMD_EVENT layout:
// [propRef(4), nameVector, eventType(1), eventData...].
func mgppHandleBinaryEvent(mgpp *Mgpp, data []byte) error {
	propPtr, rest, err := mgppDecodePropRef(mgpp, data)
	if err != nil {
		return err
	}
	if len(rest) < 1 {
		return fmt.Errorf("event data too short")
	}

	eventType := event.EventType(rest[0])
	eventData := rest[1:]
	em := event.NewEventManager(mgpp.pm)

	switch eventType {
	case event.EVENT_ACTION_VECTOR:
		actions := mgppDecodeStringVector(eventData, em)
		if len(actions) > 0 {
			e := em.CreateActionMulti(actions)
			mgpp.pm.SendExtEvent(propPtr, event.BaseEvent(e))
			e.Release()
		}

	case event.EVENT_OPENURL:
		if len(eventData) < 1 {
			return fmt.Errorf("openurl data too short")
		}
		flags := eventData[0]
		eventData = eventData[1:]
		if flags == 0 {
			return nil
		}

		args := &event.EventOpenURLArgs{}
		if flags&0x01 != 0 {
			args.URL, eventData, err = mgppDecodeString(eventData)
			if err != nil {
				return fmt.Errorf("openurl URL: %w", err)
			}
		}
		if flags&0x02 != 0 {
			args.View, eventData, err = mgppDecodeString(eventData)
			if err != nil {
				return fmt.Errorf("openurl view: %w", err)
			}
		}
		if flags&0x04 != 0 {
			args.ItemModel, eventData, err = mgppDecodePropRef(mgpp, eventData)
			if err != nil {
				return fmt.Errorf("openurl item model: %w", err)
			}
		}
		if flags&0x08 != 0 {
			args.ParentModel, eventData, err = mgppDecodePropRef(mgpp, eventData)
			if err != nil {
				return fmt.Errorf("openurl parent model: %w", err)
			}
		}
		if flags&0x10 != 0 {
			args.How, eventData, err = mgppDecodeString(eventData)
			if err != nil {
				return fmt.Errorf("openurl how: %w", err)
			}
		}
		if flags&0x20 != 0 {
			args.ParentURL, eventData, err = mgppDecodeString(eventData)
			if err != nil {
				return fmt.Errorf("openurl parent URL: %w", err)
			}
		}

		e := em.CreateOpenURLArgs(args)
		mgpp.pm.SendExtEvent(propPtr, event.BaseEvent(e))
		e.Release()

	case event.EVENT_PLAYTRACK:
		if len(eventData) < 1 {
			return fmt.Errorf("playtrack data too short")
		}
		flags := eventData[0]
		eventData = eventData[1:]
		track, rest, err := mgppDecodePropRef(mgpp, eventData)
		if err != nil {
			return fmt.Errorf("playtrack track: %w", err)
		}
		eventData = rest
		var source *prop.Prop
		sourceResolved := true
		if flags&0x01 != 0 {
			source, eventData, err = mgppDecodePropRef(mgpp, eventData)
			if err != nil {
				// C dispatches PLAYTRACK with a NULL source when the
				// optional source reference cannot be resolved.
				source = nil
				sourceResolved = false
			}
		}
		mode := 0
		if sourceResolved && len(eventData) > 0 {
			mode = int(eventData[0])
		}
		e := em.CreatePlayTrack(track, source, mode)
		mgpp.pm.SendExtEvent(propPtr, event.BaseEvent(e))
		e.Release()

	case event.EVENT_DYNAMIC_ACTION:
		e := em.CreateActionStr(string(eventData))
		mgpp.pm.SendExtEvent(propPtr, e)
		e.Release()

	case event.EVENT_SELECT_AUDIO_TRACK, event.EVENT_SELECT_SUBTITLE_TRACK:
		if len(eventData) < 1 {
			return fmt.Errorf("select track data too short")
		}
		manual := eventData[0]&0x01 != 0
		id, _, err := mgppDecodeString(eventData[1:])
		if err != nil {
			return fmt.Errorf("select track id: %w", err)
		}
		e := em.CreateSelectTrack(id, eventType, manual)
		mgpp.pm.SendExtEvent(propPtr, event.BaseEvent(e))
		e.Release()

	default:
		return fmt.Errorf("unsupported event type: %d", eventType)
	}

	return nil
}

// mgppDecodeStringVector decodes C's one-byte-length action string vector.
func mgppDecodeStringVector(data []byte, em *event.EventManager) []event.ActionType {
	var actions []event.ActionType

	for count := 0; len(data) > 0 && count < mgppMaxSetPathComponents; count++ {
		strLen := int(data[0])
		data = data[1:]
		if strLen == 0 {
			break
		}
		if strLen > len(data) {
			return nil
		}
		action := em.ActionStr2Code(string(data[:strLen]))
		if action != event.ACTION_invalid {
			actions = append(actions, action)
		}
		data = data[strLen:]
	}

	return actions
}

// mgppDecodeString decodes a C length-prefixed string from binary data.
func mgppDecodeString(data []byte) (string, []byte, error) {
	if len(data) == 0 {
		return "", data, fmt.Errorf("string length prefix is truncated")
	}
	prefixLen := 1
	strLen := uint64(data[0])
	if data[0] == 0xff {
		prefixLen = 5
		if len(data) < prefixLen {
			return "", data, fmt.Errorf("extended string length prefix is truncated")
		}
		strLen = uint64(binary.LittleEndian.Uint32(data[1:5]))
	}
	if strLen > uint64(len(data)-prefixLen) {
		return "", data, fmt.Errorf("string length %d exceeds %d bytes", strLen, len(data)-prefixLen)
	}
	end := prefixLen + int(strLen)
	return string(data[prefixLen:end]), data[end:], nil
}

// mgppHandleBinaryReqMove handles req_move command in binary mode
func mgppHandleBinaryReqMove(mgpp *Mgpp, data []byte) error {
	if len(data) < 4 {
		return fmt.Errorf("req_move data too short")
	}

	propRef := int(binary.LittleEndian.Uint32(data[0:4]))
	p := mgppResolvePropRef(mgpp, propRef)
	if p == nil {
		return fmt.Errorf("property reference %d not found", propRef)
	}

	propPtr, ok := p.(*prop.Prop)
	if !ok {
		return fmt.Errorf("invalid property type")
	}

	var before *prop.Prop
	if len(data) >= 8 {
		beforeRef := int(binary.LittleEndian.Uint32(data[4:8]))
		if beforeRef != 0 {
			bp := mgppResolvePropRef(mgpp, beforeRef)
			if bp != nil {
				before, _ = bp.(*prop.Prop)
			}
		}
	}

	// Call prop_req_move
	mgpp.pm.ReqMove(propPtr, before)
	return nil
}

// mgppHandleBinaryWantMoreChilds handles want_more_childs command in binary mode
func mgppHandleBinaryWantMoreChilds(mgpp *Mgpp, data []byte) error {
	if len(data) != 4 {
		return fmt.Errorf("want_more_childs data must be 4 bytes")
	}

	id := binary.LittleEndian.Uint32(data[0:4])
	mgpp.mu.Lock()
	sub, exists := mgpp.Subscriptions[id]
	mgpp.mu.Unlock()

	if !exists {
		return nil
	}

	// Call prop_want_more_childs if we have a subscription
	if sub.Sub != nil {
		if propSub, ok := sub.Sub.(*prop.Subscription); ok {
			mgpp.pm.WantMoreChilds(propSub)
		}
	}

	return nil
}

// mgppHandleBinarySelect handles the C STPP_CMD_SELECT layout:
// [propRef(4), nameVector].
func mgppHandleBinarySelect(mgpp *Mgpp, data []byte) error {
	propPtr, rest, err := mgppDecodePropRef(mgpp, data)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return fmt.Errorf("select data has %d trailing bytes", len(rest))
	}

	mgpp.pm.SelectChildProp(propPtr, nil)
	return nil
}

// mgppHandleBinaryImageLoad handles image load command
func mgppHandleBinaryImageLoad(mgpp *Mgpp, data []byte) error {
	if len(data) < 16 {
		return fmt.Errorf("image load data too short")
	}

	id := binary.LittleEndian.Uint32(data[0:4])
	flags := binary.LittleEndian.Uint32(data[4:8])
	reqWidth := binary.LittleEndian.Uint32(data[8:12])
	reqHeight := binary.LittleEndian.Uint32(data[12:16])
	url := string(data[16:])
	ctx, cancel := context.WithCancel(context.Background())

	mgpp.mu.Lock()
	defer mgpp.mu.Unlock()

	req := &MgppImageReq{
		ID:        id,
		URL:       url,
		ReqWidth:  reqWidth,
		ReqHeight: reqHeight,
		Flags:     flags,
		Mgpp:      mgpp,
		Cancel:    cancel,
	}
	mgpp.ImageReqs[id] = req

	// Load image asynchronously
	go mgppImageReqDo(req, ctx)

	return nil
}

// mgppHandleBinaryImageCancel handles image cancel command
func mgppHandleBinaryImageCancel(mgpp *Mgpp, data []byte) error {
	if len(data) < 4 {
		return fmt.Errorf("image cancel data too short")
	}

	id := binary.LittleEndian.Uint32(data[0:4])

	mgpp.mu.Lock()
	defer mgpp.mu.Unlock()

	if req, exists := mgpp.ImageReqs[id]; exists {
		// Cancel the request using context cancellation
		if req.Cancel != nil {
			req.Cancel()
		}
		delete(mgpp.ImageReqs, id)
	}

	return nil
}

// mgppImageReqDo loads an image and sends the response
func mgppImageReqDo(req *MgppImageReq, ctx context.Context) {
	mgpp := req.Mgpp
	defer func() {
		mgpp.mu.Lock()
		if mgpp.ImageReqs[req.ID] == req {
			delete(mgpp.ImageReqs, req.ID)
		}
		mgpp.mu.Unlock()
	}()
	if req.Cancel != nil {
		defer req.Cancel()
	}

	// Load image using backend imageloader
	var cacheControl = 0

	if mgpp.backendSystem == nil {
		req.ErrStr = "backend system not configured"
		mgppImageReqSendFail(req)
		return
	}
	result, _ := mgpp.backendSystem.Imageloader(req.URL, ctx, &cacheControl, nil, nil)

	mgpp.mu.Lock()
	defer mgpp.mu.Unlock()

	if result == nil {
		req.ErrStr = "Failed to load image"
		mgppImageReqSendFail(req)
		return
	}

	// Try to extract image data from result
	// The result type depends on backend implementation
	if imageData, ok := result.([]byte); ok {
		req.ImageData = imageData
		req.Width = uint16(req.ReqWidth)
		req.Height = uint16(req.ReqHeight)
		req.ColorPlanes = 4 // RGBA
		mgppImageReqSendReply(req)
	} else {
		req.ErrStr = "Unsupported image format"
		mgppImageReqSendFail(req)
	}
}

// mgppImageReqSendReply sends a successful image reply
func mgppImageReqSendReply(req *MgppImageReq) {
	if req.Mgpp == nil || req.Mgpp.Conn == nil {
		return
	}

	// Build reply: [STPPCmdImageReply, id(4), width(2), height(2), flags(2), colorPlanes(1), imageData...]
	buf := make([]byte, 12+len(req.ImageData))
	buf[0] = MGPPCmdImageReply
	binary.LittleEndian.PutUint32(buf[1:5], req.ID)
	binary.LittleEndian.PutUint16(buf[5:7], req.Width)
	binary.LittleEndian.PutUint16(buf[7:9], req.Height)
	binary.LittleEndian.PutUint16(buf[9:11], uint16(req.Flags))
	buf[11] = req.ColorPlanes
	copy(buf[12:], req.ImageData)

	req.Mgpp.Conn.WebSocketSend(2, buf, len(buf))
}

// mgppImageReqSendFail sends a failed image reply
func mgppImageReqSendFail(req *MgppImageReq) {
	if req.Mgpp == nil || req.Mgpp.Conn == nil {
		return
	}

	// Build fail: [STPPCmdImage_FAIL, id(4), errStr...]
	buf := make([]byte, 5+len(req.ErrStr))
	buf[0] = MGPPCmdImageFail
	binary.LittleEndian.PutUint32(buf[1:5], req.ID)
	copy(buf[5:], req.ErrStr)

	req.Mgpp.Conn.WebSocketSend(2, buf, len(buf))
}

// mgppSubBinary is the binary subscription callback
// mgppSubBinary is the binary subscription callback
// C: stpp_sub_binary (stpp.c:357-541) — binary notify layout:
// buf[0] = STPP_CMD_NOTIFY, buf[1] = notify type, wr32_le(buf+2, ss_id),
// payload at buf+6. buflen base = 1+1+4. Sent with websocket opcode 2.
func mgppSubBinary(sub *MgppSubscription, event any, args ...any) {
	if sub.Mgpp == nil || sub.Mgpp.Conn == nil {
		return
	}
	hc := sub.Mgpp.Conn

	var notifyType int
	switch ev := event.(type) {
	case int:
		notifyType = ev
	case prop.EventType:
		notifyType = int(ev)
	default:
		return
	}

	buflen := 1 + 1 + 4
	var buf []byte

	switch prop.EventType(notifyType) {
	case prop.EventSetInt:
		if len(args) == 0 {
			return
		}
		v, _ := args[0].(int)
		buflen += 4
		buf = make([]byte, buflen)
		buf[1] = MGPPSetInt
		binary.LittleEndian.PutUint32(buf[6:], uint32(v))
		ssClearProps(sub, true)
	case prop.EventSetFloat:
		if len(args) == 0 {
			return
		}
		var f float32
		switch v := args[0].(type) {
		case float32:
			f = v
		case float64:
			f = float32(v)
		}
		buflen += 4
		buf = make([]byte, buflen)
		buf[1] = MGPPSetFloat
		binary.LittleEndian.PutUint32(buf[6:], math.Float32bits(f))
		ssClearProps(sub, true)
	case prop.EventSetVoid:
		buf = make([]byte, buflen)
		buf[1] = MGPPSetVoid
		ssClearProps(sub, true)
	case prop.EventSetDir:
		buf = make([]byte, buflen)
		buf[1] = MGPPSetDir
		ssClearProps(sub, true)
	case prop.EventSetRString, prop.EventSetCString:
		if len(args) == 0 {
			return
		}
		str, _ := args[0].(string)
		buflen += len(str) + 1
		buf = make([]byte, buflen)
		buf[1] = MGPPSetString
		// C: buf[6] = event == PROP_SET_RSTRING ? va_arg(ap, int) : 0
		if prop.EventType(notifyType) == prop.EventSetRString && len(args) > 1 {
			if st, ok := args[1].(int); ok {
				buf[6] = byte(st)
			}
		}
		copy(buf[7:], str)
		ssClearProps(sub, true)

	case prop.EventAddChild:
		// C: wr32_le(buf+6, stpp_property_export_from_sub(...)->sp_id)
		// flags & PROP_ADD_SELECTED → STPP_ADD_CHILD_SELECTED else
		// STPP_ADD_CHILDS. Go EventAddChild args are (child, parent);
		// the C flag is gen_add_flags = (child == parent->hp_selected).
		if len(args) == 0 {
			return
		}
		p, _ := args[0].(*prop.Prop)
		var parent *prop.Prop
		if len(args) > 1 {
			parent, _ = args[1].(*prop.Prop)
		}
		buflen += 4
		buf = make([]byte, buflen)
		binary.LittleEndian.PutUint32(buf[6:], mgppPropertyExport(sub, p, true).ID)
		if parent != nil && parent.GetSelectedChild() == p {
			buf[1] = MGPPAddChildSelected
		} else {
			buf[1] = MGPPAddChilds
		}
	case prop.EventAddChildBefore:
		// Go args are (child, parent, before); C passes (p, before).
		if len(args) == 0 {
			return
		}
		p, _ := args[0].(*prop.Prop)
		var before *prop.Prop
		if len(args) > 2 {
			before, _ = args[2].(*prop.Prop)
		}
		buflen += 8
		buf = make([]byte, buflen)
		binary.LittleEndian.PutUint32(buf[6:], spID(spGet(before, sub)))
		binary.LittleEndian.PutUint32(buf[10:], mgppPropertyExport(sub, p, true).ID)
		buf[1] = MGPPAddChildsBefore
	case prop.EventAddChildVector, prop.EventAddChildVectorDirect:
		if len(args) == 0 {
			return
		}
		pv, _ := args[0].([]*prop.Prop)
		buflen += len(pv) * 4
		buf = make([]byte, buflen)
		for i, p := range pv {
			binary.LittleEndian.PutUint32(buf[6+i*4:], mgppPropertyExport(sub, p, true).ID)
		}
		buf[1] = MGPPAddChilds
	case prop.EventAddChildVectorBefore:
		// Go args are (children, before); C passes (pv, before).
		if len(args) == 0 {
			return
		}
		pv, _ := args[0].([]*prop.Prop)
		var before *prop.Prop
		if len(args) > 1 {
			before, _ = args[1].(*prop.Prop)
		}
		buflen += len(pv)*4 + 4
		buf = make([]byte, buflen)
		binary.LittleEndian.PutUint32(buf[6:], spID(spGet(before, sub)))
		for i, p := range pv {
			binary.LittleEndian.PutUint32(buf[10+i*4:], mgppPropertyExport(sub, p, true).ID)
		}
		buf[1] = MGPPAddChildsBefore
	case prop.EventDelChild:
		if len(args) == 0 {
			return
		}
		p, _ := args[0].(*prop.Prop)
		spv := sub.Mgpp.pm.TagClear(p, sub)
		sp, _ := spv.(*MgppProp)
		if sp == nil {
			return
		}
		buflen += 4
		buf = make([]byte, buflen)
		binary.LittleEndian.PutUint32(buf[6:], sp.ID)
		buf[1] = MGPPDelChild
		mgppPropertyUnexportFromSub(sub, sp)
	case prop.EventMoveChild:
		// Go args are (child, parent, before); C passes (p, before).
		if len(args) == 0 {
			return
		}
		p, _ := args[0].(*prop.Prop)
		var before *prop.Prop
		if len(args) > 2 {
			before, _ = args[2].(*prop.Prop)
		}
		if before != nil {
			buflen += 8
		} else {
			buflen += 4
		}
		buf = make([]byte, buflen)
		binary.LittleEndian.PutUint32(buf[6:], spID(spGet(p, sub)))
		if before != nil {
			binary.LittleEndian.PutUint32(buf[10:], spID(spGet(before, sub)))
		}
		buf[1] = MGPPMoveChild
	case prop.EventSelectChild:
		if len(args) == 0 {
			return
		}
		p, _ := args[0].(*prop.Prop)
		buflen += 4
		buf = make([]byte, buflen)
		binary.LittleEndian.PutUint32(buf[6:], spID(spGet(p, sub)))
		buf[1] = MGPPSelectChild
	case prop.EventValueProp:
		if len(args) == 0 {
			return
		}
		p, _ := args[0].(*prop.Prop)
		// C: skip if the head of ss_value_props already wraps p
		if len(sub.ValueProps) > 0 && sub.ValueProps[0].Prop == p {
			return
		}
		ssClearProps(sub, false)
		buflen += 4
		buf = make([]byte, buflen)
		binary.LittleEndian.PutUint32(buf[6:], mgppPropertyExport(sub, p, false).ID)
		buf[1] = MGPPValueProp
	case prop.EventWantMoreChilds:
		return
	case prop.EventHaveMoreChildsYes:
		buf = make([]byte, buflen)
		buf[1] = MGPPHaveMoreChildsYes
	case prop.EventHaveMoreChildsNo:
		buf = make([]byte, buflen)
		buf[1] = MGPPHaveMoreChildsNo
	default:
		// C: printf("STPP SUB BINARY cant handle event %d\n", event)
		return
	}

	if buf == nil {
		return
	}
	buf[0] = MGPPCmdNotify
	binary.LittleEndian.PutUint32(buf[2:], sub.ID)
	hc.WebSocketSend(2, buf, len(buf))
}

// mgppDecodePropRef resolves a C STPP property reference, including its
// trailing one-byte-length name vector, and returns the unconsumed payload.
func mgppDecodePropRef(mgpp *Mgpp, data []byte) (*prop.Prop, []byte, error) {
	if len(data) < 4 {
		return nil, nil, fmt.Errorf("property reference too short")
	}
	propRef := int(binary.LittleEndian.Uint32(data[:4]))
	ref := mgppResolvePropRef(mgpp, propRef)
	if ref == nil {
		return nil, nil, fmt.Errorf("property reference %d not found", propRef)
	}
	propPtr, ok := ref.(*prop.Prop)
	if !ok {
		return nil, nil, fmt.Errorf("invalid property type")
	}

	data = data[4:]
	components := make([]string, 0, 4)
	for {
		if len(data) == 0 {
			return nil, nil, fmt.Errorf("property reference name vector is unterminated")
		}
		length := int(data[0])
		data = data[1:]
		if length == 0 {
			break
		}
		if length > len(data) {
			return nil, nil, fmt.Errorf("property reference component length %d exceeds %d bytes", length, len(data))
		}
		if len(components) >= mgppMaxSetPathComponents {
			return nil, nil, fmt.Errorf("property reference path exceeds %d components", mgppMaxSetPathComponents)
		}
		components = append(components, string(data[:length]))
		data = data[length:]
	}

	if len(components) != 0 {
		propPtr = propPtr.ResolvePathNoIndex(components, true)
		if propPtr == nil {
			return nil, nil, fmt.Errorf("property reference path %v not found", components)
		}
	}
	return propPtr, data, nil
}

// decodeStringVector decodes a string vector from binary data
func decodeStringVector(data []byte) ([]string, error) {
	var result []string
	offset := 0

	for offset < len(data) {
		length := int(data[offset])
		offset++
		if length == 0 {
			break
		}
		if offset+length > len(data) {
			break
		}
		if len(result) == mgppMaxSetPathComponents {
			return nil, fmt.Errorf("SUBSCRIBE name vector exceeds %d components", mgppMaxSetPathComponents)
		}
		result = append(result, string(data[offset:offset+length]))
		offset += length
	}

	return result, nil
}
