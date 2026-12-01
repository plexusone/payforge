package payforgetest

import (
	"context"
	"testing"
	"time"

	"github.com/plexusone/payforge"
	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

// Next checks that an EntitlementSink that keeps what is set to happen to an
// account keeps it as the lifecycle relies on. make returns a fresh sink and a
// function that reads back what the host holds for an account; ok is false when
// it has no entitlement. A sink that does not keep Next need not pass it.
func Next(t *testing.T, make func(t *testing.T) (s payforge.EntitlementSink, get func(subject string) (next payforge.Next, ok bool))) {
	t.Helper()
	ctx := context.Background()
	at := time.Unix(1795000000, 0).UTC()
	ends := payforge.Next{Kind: payforge.NextEnds, At: at, Plan: "free"}
	changes := payforge.Next{Kind: payforge.NextChanges, At: at, Plan: "plus", Interval: pricingspec.IntervalMonth}
	apply := func(t *testing.T, s payforge.EntitlementSink, n payforge.Next, unknown bool) {
		t.Helper()
		if err := s.Apply(ctx, payforge.Entitlement{
			Subject: "org-1", Plan: "business", Granted: true, SubscribedPlan: "business", Status: "active", ValidUntil: at,
			SubscriptionID: "sub_1", CustomerID: "cus_1", Origin: payforge.OriginSubscription, EventID: "evt_1", Next: n, NextUnknown: unknown,
		}); err != nil {
			t.Fatal(err)
		}
	}
	same := func(a, b payforge.Next) bool {
		return a.Kind == b.Kind && a.At.Equal(b.At) && a.Plan == b.Plan && a.Interval == b.Interval
	}
	held := func(t *testing.T, get func(string) (payforge.Next, bool), want payforge.Next) {
		t.Helper()
		if got, ok := get("org-1"); !ok || !same(got, want) {
			t.Fatalf("held %+v, %v, want %+v", got, ok, want)
		}
	}

	t.Run("what is next is held, replaced and cleared", func(t *testing.T) {
		s, get := make(t)
		for _, n := range []payforge.Next{changes, changes, ends, {}, ends, changes, {Kind: payforge.NextChanges, At: at}, {}} {
			apply(t, s, n, false)
			held(t, get, n)
		}
	})
	t.Run("one that could not be read leaves what is held", func(t *testing.T) {
		s, get := make(t)
		apply(t, s, changes, false)
		apply(t, s, payforge.Next{}, true)
		held(t, get, changes)
	})
	t.Run("one that was read in part replaces what is held", func(t *testing.T) {
		s, get := make(t)
		apply(t, s, changes, false)
		apply(t, s, ends, true)
		held(t, get, ends)
	})
	t.Run("the subscription ending clears it", func(t *testing.T) {
		s, get := make(t)
		apply(t, s, ends, false)
		if err := s.Apply(ctx, payforge.Entitlement{Subject: "org-1", Plan: "free", Origin: payforge.OriginSubscription, EventID: "evt_2"}); err != nil {
			t.Fatal(err)
		}
		held(t, get, payforge.Next{})
	})
}
