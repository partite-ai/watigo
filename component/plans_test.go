//go:build (arm64 || amd64) && (darwin || linux || windows)

package component_test

import (
	"context"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/rt"
	"github.com/partite-ai/watigo/internal/testenv"
)

// A component's plans for the Go host functions it calls go with it: a
// linker that outlives many components keeps none of theirs, so its host
// calls don't slow down as components come and go.
func TestHostPlansFreedWithComponent(t *testing.T) {
	e := testenv.MustEngine(t)
	l := component.NewLinker(e)
	defer l.Close()
	if err := coreDefineHost(l, &coreTestHost{}); err != nil {
		t.Fatal(err)
	}
	if err := coreDefineEchoHost(l, false); err != nil {
		t.Fatal(err)
	}
	entries := func() int {
		th := rt.AcquireThread()
		defer rt.ReleaseThread(th)
		return int(th.Call0(rt.Sym.PlanEntries))
	}
	before := entries()
	for i := range 20 {
		// A new component each time, as a server loading components does.
		c := testenv.Component(t, e, "guest")
		pre, err := l.InstantiatePre(c)
		if err != nil {
			t.Fatal(err)
		}
		s := watigo.NewStore(e)
		inst, err := pre.Instantiate(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		callAddOne := coreBind[func(context.Context, *component.Instance, uint32) (uint32, error)](t, pre, "call-add-one")
		if r, err := callAddOne(context.Background(), inst, 3); err != nil || r != 3 {
			t.Fatalf("call-add-one(3) = %d, %v", r, err)
		}
		if i == 0 && entries() == before {
			t.Fatal("calling add-one made no plan")
		}
		s.Close()
		pre.Close()
		c.Close()
	}
	if after := entries(); after != before {
		t.Fatalf("%d plan entries after closing every component; %d before", after, before)
	}
}
