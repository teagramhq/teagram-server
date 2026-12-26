package mtproto

import "slices"

// heldChanges indexes the changes an admitted frame holds acknowledgements for.
// Each entry of the frame looks them up under writeMu, so nothing here may cost
// more the more of them there are.
type heldChanges struct {
	byID map[int64]*authorizationChange
	// dependents lists, per request, the changes waiting on it by invokeAfterMsg.
	dependents map[int64][]int64
	// ids holds the msg_ids for newest, which sorts them when unsorted and drops
	// removed ones from the end as it meets them.
	ids      []int64
	unsorted bool
	// running counts the changes dispatch has started, and taken holds those it
	// has taken up but not started.
	running int
	taken   map[int64]struct{}
}

func (h *heldChanges) add(change authorizationChange) {
	if held, ok := h.byID[change.msgID]; ok {
		// A repeated msg_id is held until it settles, whatever either copy waits on.
		if held.after != change.after {
			held.after = 0
		}
		return
	}
	if h.byID == nil {
		h.byID = make(map[int64]*authorizationChange)
		h.dependents = make(map[int64][]int64)
		h.taken = make(map[int64]struct{})
	}
	h.byID[change.msgID] = &change
	h.ids = append(h.ids, change.msgID)
	h.unsorted = true
	if change.after != 0 {
		h.dependents[change.after] = append(h.dependents[change.after], change.msgID)
	}
}

func (h *heldChanges) remove(msgID int64) {
	change, ok := h.byID[msgID]
	if !ok {
		return
	}
	if change.running {
		h.running--
	}
	delete(h.byID, msgID)
	delete(h.taken, msgID)
}

// take records that dispatch has taken up msgID.
func (h *heldChanges) take(msgID int64) {
	if change, ok := h.byID[msgID]; ok && !change.running {
		h.taken[msgID] = struct{}{}
	}
}

// start records that dispatch has started msgID.
func (h *heldChanges) start(msgID int64) {
	if change, ok := h.byID[msgID]; ok && !change.running {
		change.running = true
		h.running++
		delete(h.taken, msgID)
	}
}

// removeDependents removes the changes that waited on msgID, which failed.
func (h *heldChanges) removeDependents(msgID int64) {
	for _, id := range h.dependents[msgID] {
		if change, ok := h.byID[id]; ok && change.after == msgID {
			h.remove(id)
		}
	}
	delete(h.dependents, msgID)
}

// newest returns the highest held msg_id, or 0.
func (h *heldChanges) newest() int64 {
	if h.unsorted {
		slices.Sort(h.ids)
		h.unsorted = false
	}
	for n := len(h.ids); n > 0; n = len(h.ids) {
		if _, ok := h.byID[h.ids[n-1]]; ok {
			return max(0, h.ids[n-1])
		}
		h.ids = h.ids[:n-1]
	}
	return 0
}
