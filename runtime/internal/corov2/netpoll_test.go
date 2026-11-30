package corov2

import "testing"

func TestSchedulerOnlyInterruptsBlockingNetpoll(t *testing.T) {
	s := newTestScheduler(t, 1)
	s.exitOnMain = true
	ready := new(G)
	wakes := 0
	s.SetNetpollHooks(func(delay int64) *G {
		s.wakeWorker(true)
		if delay == 0 {
			if wakes != 0 {
				t.Fatal("nonblocking netpoll received an unnecessary wakeup")
			}
			return nil
		}
		if wakes != 1 {
			t.Fatal("blocking netpoll was not interrupted")
		}
		return ready
	}, func() { wakes++ }, nil)
	if got := s.findRunnable(&s.ps[0], false); got != ready {
		t.Fatalf("findRunnable returned %p, want %p", got, ready)
	}
}

func TestNetpollBatchCountsWakesBeforeParkCommit(t *testing.T) {
	np := &Netpoller{waiters: 4}
	beforePark := &G{parkState: parkArmed}
	first, second := &G{parkState: parked}, &G{parkState: parked}
	var batch netpollReadyBatch
	batch.add(beforePark)
	batch.add(first)
	batch.add(nil)
	batch.add(second)
	if got := batch.finish(np); got != first || first.next != second || second.next != nil {
		t.Fatal("the poll batch lost FIFO order or returned an unparked goroutine")
	}
	if atomicLoadU32(&beforePark.parkState) != parkWoken || atomicLoadI64(&np.waiters) != 1 {
		t.Fatal("the batch missed a wake before park commit or miscounted its waiters")
	}
}

func TestNetpollExtendsDeadlineWithoutMovingTimer(t *testing.T) {
	now := int64(100)
	sched := NewScheduler(1, Hooks{NowNs: func() int64 { return now }})
	np := NewNetpoller(sched)
	pd := &PollDesc{np: np}
	p := &sched.ps[0]

	np.SetDeadline(pd, 20, 'r'+'w')
	now = 110
	np.SetDeadline(pd, 30, 'r')
	if pd.rt.deadline != 120 || pd.wt.deadline != 120 {
		t.Fatal("an extension must leave an earlier wakeup armed")
	}

	now = 120
	if sched.fireDueTimers(p, false) != 2 {
		t.Fatal("expected both timers at the original deadline")
	}
	if np.Reset(pd, 'r') != PollNoError || pd.rt.deadline != 140 {
		t.Fatal("the original read wakeup must defer to the extended deadline")
	}
	if np.Reset(pd, 'w') != PollErrTimeout {
		t.Fatal("the original write deadline must still expire")
	}

	seq := pd.rseq
	np.SetDeadline(pd, 1, 'r')
	np.deadlineFired(pd, seq, true)
	if pd.rt.deadline != 121 || np.Reset(pd, 'r') != PollNoError {
		t.Fatal("moving a deadline earlier must invalidate older callbacks")
	}
	now = 121
	sched.fireDueTimers(p, false)
	if np.Reset(pd, 'r') != PollErrTimeout {
		t.Fatal("the earlier read deadline must expire")
	}

	np.SetDeadline(pd, 20, 'w')
	seq = pd.wseq
	np.SetDeadline(pd, 0, 'w')
	now = 151
	np.deadlineFired(pd, seq, false)
	if sched.fireDueTimers(p, false) != 0 || np.Reset(pd, 'w') != PollNoError {
		t.Fatal("clearing a deadline must cancel the timer and invalidate callbacks")
	}
}
