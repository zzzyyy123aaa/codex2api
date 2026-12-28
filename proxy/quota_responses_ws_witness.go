package proxy

import (
	"context"
	"sync/atomic"
)

// SocketWriteWitness is an optional in-process test probe for one turn.
// The counter detects duplicate writes even with the same ID. Peer receipt
// and the controller's Begin records remain independent of this observation.
type SocketWriteWitness struct {
	Count atomic.Uint64
	ID    atomic.Pointer[string]
}

type socketWriteWitnessKey struct{}

func (w *SocketWriteWitness) WithContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, socketWriteWitnessKey{}, w)
}

// SocketGate captures the test probe outside the write lock. No callback,
// queue, or network metadata is introduced at the final write boundary.
func (p *QuotaWritePermit) SocketGate() func() (*QuotaSend, error) {
	if p.Enforced() {
		if w, _ := p.ctx.Value(socketWriteWitnessKey{}).(*SocketWriteWitness); w != nil {
			return func() (*QuotaSend, error) {
				send, err := p.Consume()
				if err == nil {
					id := send.AttemptID()
					w.ID.Store(&id)
					w.Count.Add(1)
				}
				return send, err
			}
		}
	}
	return p.Consume
}
