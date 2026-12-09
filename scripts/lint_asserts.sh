#!/usr/bin/env bash
# lint gate: blocks fragile type assertions on callback args — the bug
# class where an ext-event delivered as a subtype (EventPayload,
# EventActionVector, ...) silently fails a plain .(*event.Event)
# assertion and the action is dropped. Receivers must use
# event.BaseEvent, which unwraps both the flattened *Event and any
# subtype exposing AsEvent().
#
# Exempt: event.go internals (BaseEvent/AsEvent implementations),
#         test files, comments mentioning the pattern.
set -u
fail=0

# 1. .(*event.Event) assertions outside event package internals
hits=$(grep -rn '\.(\*event\.Event)\|\.(\*Event)' --include='*.go' internal/ cmd/ \
  | grep -v '_test.go' | grep -v 'internal/event/event.go' | grep -v 'BaseEvent\|AsEvent\|// args\[0\]' || true)
if [ -n "$hits" ]; then echo "FAIL: (*event.Event) assertions:"; echo "$hits"; fail=1; fi

# 2. hard prop-arg assertions (args[i].(*Prop) without comma-ok — panics)
hits=$(grep -rn 'args\[[0-9]\]\.(\*propcore\.Prop)\|args\[[0-9]\]\.(\*prop\.Prop)\|args\[[0-9]\]\.(\*Prop)' --include='*.go' internal/ \
  | grep -v '_test.go' || true)
if [ -n "$hits" ]; then echo "WARN: prop-arg assertions (audit each):"; echo "$hits" | head -20; fi

[ "$fail" = 0 ] && echo "lint-asserts: OK"
exit $fail
