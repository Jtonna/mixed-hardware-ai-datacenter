package pool

import "testing"

// EngineFacts says whether a heartbeat has come since the agent
// registered: not before the first one, and again not after it registers
// anew (see #86).
func TestEngineFactsAwaitFirstReport(t *testing.T) {
	r := newRig(t)
	r.p.Register(regReq(upID))
	if f, ok := r.p.EngineFacts(upID); !ok || !f.AwaitingFirstReport {
		t.Fatalf("registered, no heartbeat: facts %+v ok %v, want awaiting the first report", f, ok)
	}
	r.heartbeat(upID)
	if f, ok := r.p.EngineFacts(upID); !ok || f.AwaitingFirstReport {
		t.Fatalf("after a heartbeat: facts %+v ok %v, want reported", f, ok)
	}
	r.p.Register(regReq(upID))
	if f, ok := r.p.EngineFacts(upID); !ok || !f.AwaitingFirstReport {
		t.Fatalf("registered again: facts %+v ok %v, want awaiting the first report", f, ok)
	}
}
