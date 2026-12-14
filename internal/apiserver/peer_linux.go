package apiserver

import (
	"net"

	"github.com/AitorConS/jerboa/internal/peercred"
)

// unattributedPeer is the shared bucket for peers whose owner cannot be
// found. On Linux that should not happen for a live loopback connection, so
// whatever lands here is capped like any single peer rather than left to take
// every slot.
const unattributedPeer = "unattributed"

// loopbackOwner finds the user owning the client end of a loopback TCP
// connection (see peercred.LoopbackOwner).
func loopbackOwner(local, remote *net.TCPAddr) (uint32, bool) {
	return peercred.LoopbackOwner(local, remote)
}
