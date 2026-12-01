package corov2

import "testing"

func TestTimerHeapMovesAndRemoves(t *testing.T) {
	var h timerHeap
	var timers [64]Timer
	var random uint32 = 1
	for step := 0; step < 2048; step++ {
		random = random*1664525 + 1013904223
		timer := &timers[(random>>16)%uint32(len(timers))]
		deadline := int64(random % 131)
		switch {
		case !timer.active:
			timer.deadline = deadline
			h.push(timer)
		case random&7 < 3:
			if !h.remove(timer) || timer.heapIdx != -1 || timer.active {
				t.Fatalf("step %d: timer was not removed", step)
			}
		default:
			h.update(timer, deadline)
		}
		for i, item := range h.items {
			if !item.active || int(item.heapIdx) != i || i > 0 && h.items[(i-1)/2].deadline > item.deadline {
				t.Fatalf("step %d: invalid heap entry at %d", step, i)
			}
		}
	}
	var last int64
	for len(h.items) > 0 {
		timer := h.pop()
		if timer.deadline < last || timer.active || timer.heapIdx != -1 {
			t.Fatalf("invalid popped timer at deadline %d, previous %d", timer.deadline, last)
		}
		last = timer.deadline
	}
}
