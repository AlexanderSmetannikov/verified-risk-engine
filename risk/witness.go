package risk

import "sync"

// Witness runs two orders for 8 each, with position 90 and limit 100.
// For Naive only, both callers pause AFTER checking and BEFORE adding.
// This forces a legal interleaving without ever forging an atomic value.
func Witness(kind string) (accepted int, reserved int64) {
	g := New(kind, 90, 100)
	defer g.Close()
	if b, ok := g.(*naiveGate); ok {
		var checked sync.WaitGroup
		checked.Add(2)
		b.afterCheck = func() { checked.Done(); checked.Wait() }
	}
	start := make(chan struct{})
	replies := make(chan bool, 2)
	for range 2 {
		go func() { <-start; replies <- g.TryReserve(8) }()
	}
	close(start)
	for range 2 {
		if <-replies {
			accepted++
		}
	}
	return accepted, g.Reserved()
}
