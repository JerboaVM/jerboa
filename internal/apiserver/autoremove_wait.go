package apiserver

import (
	"context"
	"time"

	"github.com/AitorConS/jerboa/internal/vm"
)

// autoRemoveStopWait bounds how long a stop of a run --rm VM waits for its
// removal. The removal starts once the VM has ended and normally takes
// milliseconds; it can wait for an attach client to collect the final
// result (autoRemoveSession), and a stop never waits for that longer than
// this. A variable so tests can shorten it.
var autoRemoveStopWait = 10 * time.Second

// trackAutoRemove records that the --rm removal of v is pending, so that a
// stop of v can wait for it (awaitAutoRemove). It is called before the
// goroutine that removes v starts, and again by that goroutine, which ends
// the record with the returned func; repeated calls share one record.
func (s *Server) trackAutoRemove(v *vm.VM) (end func()) {
	s.autoRemoveMu.Lock()
	defer s.autoRemoveMu.Unlock()
	if s.autoRemoving == nil {
		s.autoRemoving = make(map[*vm.VM]chan struct{})
	}
	ch, ok := s.autoRemoving[v]
	if !ok {
		ch = make(chan struct{})
		s.autoRemoving[v] = ch
	}
	return func() {
		s.autoRemoveMu.Lock()
		defer s.autoRemoveMu.Unlock()
		if s.autoRemoving[v] == ch {
			delete(s.autoRemoving, v)
			close(ch)
		}
	}
}

// awaitAutoRemove waits until the pending --rm removal of v, if any, has
// ended. A stop returns when the VM has stopped, and the removal follows a
// moment later: without this wait a client that runs a new VM with the same
// name right after stop returned could find the name still in use. It gives
// up after autoRemoveStopWait or when ctx ends: the VM is stopped either way,
// and it is removed as soon as nothing holds it.
func (s *Server) awaitAutoRemove(ctx context.Context, v *vm.VM) {
	if v == nil || !v.Cfg.AutoRemove {
		return
	}
	s.autoRemoveMu.Lock()
	ch := s.autoRemoving[v]
	s.autoRemoveMu.Unlock()
	if ch == nil {
		return
	}
	t := time.NewTimer(autoRemoveStopWait)
	defer t.Stop()
	select {
	case <-ch:
	case <-ctx.Done():
	case <-t.C:
	}
}
