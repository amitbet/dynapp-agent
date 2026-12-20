package hosted

import (
	"strings"
	"testing"
	"time"
)

func newTestOps(t *testing.T) *serviceOps {
	t.Helper()
	sb := &serviceSandbox{host: &hostAPI{}}
	inst := sb.newInstance()
	t.Cleanup(func() { inst.cancel(); inst.ops.wait(time.After(5 * time.Second)) })
	return &inst.ops
}

// waitDone waits until n completions are listed and takes them.
func waitDone(t *testing.T, o *serviceOps, n int) []uint32 {
	t.Helper()
	var ids []uint32
	deadline := time.Now().Add(10 * time.Second)
	for len(ids) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d completions", len(ids), n)
		}
		got, _ := o.take(1024)
		ids = append(ids, got...)
		if len(got) == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	return ids
}

func isBusy(reply []byte) bool { return strings.Contains(string(reply), `"Busy"`) }

// TestServiceOpsOutstandingUntilCollected: an op counts against the limit
// until its result is collected, not only while it runs.
func TestServiceOpsOutstandingUntilCollected(t *testing.T) {
	o := newTestOps(t)
	for i := 0; i < maxServiceOps; i++ {
		o.start("uuid", nil)
	}
	ids := waitDone(t, o, maxServiceOps)
	for _, id := range ids {
		if reply, ok := o.peek(id); !ok || isBusy(reply) {
			t.Fatalf("op %d: %s", id, reply)
		}
	}
	// Every op has finished but none was collected: one more is refused.
	extra := o.start("uuid", nil)
	waitDone(t, o, 1)
	if reply, _ := o.result(extra); !isBusy(reply) {
		t.Fatalf("an op past the outstanding limit: %s", reply)
	}
	if _, ok := o.result(ids[0]); !ok {
		t.Fatal("no result")
	}
	again := o.start("uuid", nil)
	waitDone(t, o, 1)
	if reply, _ := o.result(again); isBusy(reply) {
		t.Fatalf("after collecting one: %s", reply)
	}
	for _, id := range ids[1:] {
		o.result(id)
	}
	if o.outstanding != 0 || o.retained != 0 || len(o.held) != 0 {
		t.Fatalf("outstanding %d, retained %d, held %d", o.outstanding, o.retained, len(o.held))
	}
}

// TestServiceOpsRetainedBytes refuses new ops while uncollected replies
// hold more than the budget.
func TestServiceOpsRetainedBytes(t *testing.T) {
	o := newTestOps(t)
	o.mu.Lock()
	big := o.newIDLocked()
	o.held[big] = allowanceNone
	o.mu.Unlock()
	o.complete(big, make([]byte, maxRetainedResultBytes+1))
	waitDone(t, o, 1)
	refused := o.start("uuid", nil)
	waitDone(t, o, 1)
	if reply, _ := o.result(refused); !isBusy(reply) || !strings.Contains(string(reply), "MiB") {
		t.Fatalf("over the byte budget: %s", reply)
	}
	o.result(big)
	accepted := o.start("uuid", nil)
	waitDone(t, o, 1)
	if reply, _ := o.result(accepted); isBusy(reply) {
		t.Fatalf("under the budget: %s", reply)
	}
}

// TestServiceOpsUncollectedTrap: ids that are never collected, even Busy
// ones, trap the guest instead of growing without bound.
func TestServiceOpsUncollectedTrap(t *testing.T) {
	o := newTestOps(t)
	for i := 0; i < maxUncollectedOps; i++ {
		o.start("service.ready", nil)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("no trap")
		}
	}()
	o.start("service.ready", nil)
}

// peek returns id's reply without collecting it .
func (o *serviceOps) peek(id uint32) ([]byte, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	reply, ok := o.results[id]
	return reply, ok
}

// TestServiceOpsDatabaseWithoutWorkers: db.* ops never wait for a worker
// slot, so statements waiting on locks or guest callbacks cannot starve
// the ops the guest needs.
func TestServiceOpsDatabaseWithoutWorkers(t *testing.T) {
	h := newDBHost(t)
	sb := &serviceSandbox{host: h}
	inst := sb.newInstance()
	t.Cleanup(func() { inst.cancel(); inst.ops.wait(time.After(5 * time.Second)) })
	o := &inst.ops
	for i := 0; i < serviceWorkers; i++ {
		o.workers <- struct{}{}
	}
	defer func() {
		for i := 0; i < serviceWorkers; i++ {
			<-o.workers
		}
	}()
	id := o.start("db.query", []byte(`{"sql":"SELECT 1 AS one"}`))
	waitDone(t, o, 1)
	if reply, _ := o.result(id); !strings.Contains(string(reply), `"one"`) {
		t.Fatalf("db.query with every worker busy: %s", reply)
	}
}
