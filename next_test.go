package payforge_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/plexusone/payforge"
	"github.com/plexusone/payforge/payforgetest"
	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

var (
	month = pricingspec.IntervalMonth
	year  = pricingspec.IntervalYear
	later = periodEnd.Add(30 * 24 * time.Hour)
)

func items(keys ...string) []payforge.SubscriptionItem { return sub("", "", keys...).Items }

func TestLifecycleNext(t *testing.T) {
	const plus, plusYear, business = "taskboard/plus/month", "taskboard/plus/year", "taskboard/business/month"
	change := func(at time.Time, keys ...string) *payforge.UpcomingChange {
		return &payforge.UpcomingChange{At: at, Items: items(keys...)}
	}
	with := func(s payforge.SubscriptionState, f func(*payforge.SubscriptionState)) payforge.SubscriptionState {
		f(&s)
		return s
	}
	active := func(key string) payforge.SubscriptionState { return sub("sub_1", "active", key) }
	second := func(key string) payforge.SubscriptionState { return sub("sub_2", "active", key) }
	for _, tc := range []struct {
		name string
		subs []payforge.SubscriptionState
		want payforge.Next
	}{
		{"renews", []payforge.SubscriptionState{active(plus)}, payforge.Next{}},
		{"canceled, as a date", []payforge.SubscriptionState{with(active(plus), func(s *payforge.SubscriptionState) { s.CancelAt = periodEnd })},
			payforge.Next{Kind: payforge.NextEnds, At: periodEnd, Plan: "free"}},
		{"canceled, as a flag", []payforge.SubscriptionState{with(active(plus), func(s *payforge.SubscriptionState) { s.CancelAtPeriodEnd = true })},
			payforge.Next{Kind: payforge.NextEnds, At: periodEnd, Plan: "free"}},
		{"canceled at another date than the period's end", []payforge.SubscriptionState{with(active(plus), func(s *payforge.SubscriptionState) { s.CancelAt, s.CancelAtPeriodEnd = later, true })},
			payforge.Next{Kind: payforge.NextEnds, At: later, Plan: "free"}},
		{"downgrade", []payforge.SubscriptionState{with(active(business), func(s *payforge.SubscriptionState) { s.Upcoming = change(periodEnd, plus) })},
			payforge.Next{Kind: payforge.NextChanges, At: periodEnd, Plan: "plus", Interval: month}},
		{"shorter interval", []payforge.SubscriptionState{with(active(plusYear), func(s *payforge.SubscriptionState) { s.Upcoming = change(periodEnd, plus) })},
			payforge.Next{Kind: payforge.NextChanges, At: periodEnd, Plan: "plus", Interval: month}},
		{"to a price the spec does not have", []payforge.SubscriptionState{with(active(plus), func(s *payforge.SubscriptionState) { s.Upcoming = change(periodEnd, "taskboard/enterprise/month") })},
			payforge.Next{Kind: payforge.NextChanges, At: periodEnd}},
		{"another app's price", []payforge.SubscriptionState{with(active(plus), func(s *payforge.SubscriptionState) { s.Upcoming = change(periodEnd, "other/business/month") })},
			payforge.Next{Kind: payforge.NextChanges, At: periodEnd}},
		{"same plan and interval, such as a quantity", []payforge.SubscriptionState{with(active(plus), func(s *payforge.SubscriptionState) { s.Upcoming = change(periodEnd, plus) })},
			payforge.Next{Kind: payforge.NextChanges, At: periodEnd}},
		{"scheduled to end", []payforge.SubscriptionState{with(active(plus), func(s *payforge.SubscriptionState) {
			s.Upcoming = &payforge.UpcomingChange{At: later, Ends: true}
		})}, payforge.Next{Kind: payforge.NextEnds, At: later, Plan: "free"}},
		{"ends and changes at once: it ends", []payforge.SubscriptionState{with(active(business), func(s *payforge.SubscriptionState) { s.Upcoming, s.CancelAt = change(periodEnd, plus), periodEnd })},
			payforge.Next{Kind: payforge.NextEnds, At: periodEnd, Plan: "free"}},
		{"changes before it ends", []payforge.SubscriptionState{with(active(business), func(s *payforge.SubscriptionState) { s.Upcoming, s.CancelAt = change(periodEnd, plus), later })},
			payforge.Next{Kind: payforge.NextChanges, At: periodEnd, Plan: "plus", Interval: month}},
		{"ends with a smaller plan beside it", []payforge.SubscriptionState{second(plus), with(active(business), func(s *payforge.SubscriptionState) { s.CancelAt = periodEnd })},
			payforge.Next{Kind: payforge.NextEnds, At: periodEnd, Plan: "plus", Interval: month}},
		{"ends with the same plan beside it: nothing changes", []payforge.SubscriptionState{second(plus), with(active(plus), func(s *payforge.SubscriptionState) { s.CancelAt = periodEnd })},
			payforge.Next{}},
		{"downgrade below the plan beside it", []payforge.SubscriptionState{
			with(active(business), func(s *payforge.SubscriptionState) { s.Upcoming = change(periodEnd, "taskboard/free/month") }), second(plus)},
			// Free has no price, so the change is not one the spec knows.
			payforge.Next{Kind: payforge.NextChanges, At: periodEnd}},
		{"past due and canceled", []payforge.SubscriptionState{with(sub("sub_1", "past_due", plus), func(s *payforge.SubscriptionState) { s.CancelAt = periodEnd })},
			payforge.Next{Kind: payforge.NextEnds, At: periodEnd, Plan: "free"}},
		{"not granting", []payforge.SubscriptionState{with(sub("sub_1", "unpaid", plus), func(s *payforge.SubscriptionState) { s.CancelAt = periodEnd })}, payforge.Next{}},
		{"no subscription", nil, payforge.Next{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.reader.subs = tc.subs
			res := r.handle(t, subEvent("evt_1", payforge.EventSubscriptionUpdated, active(plus)))
			if res.Entitlement == nil || res.Entitlement.Next != tc.want {
				t.Fatalf("next = %+v, want %+v", res.Entitlement, tc.want)
			}
		})
	}
}

// Next announces; what is granted follows the subscription's status alone.
func TestLifecycleNextChangesNothingGranted(t *testing.T) {
	r := newRig(t)
	s := sub("sub_1", "active", "taskboard/business/month")
	s.CancelAt, s.Upcoming = periodEnd, &payforge.UpcomingChange{At: periodEnd, Items: items("taskboard/plus/month")}
	r.reader.subs = []payforge.SubscriptionState{s}
	e := *r.handle(t, subEvent("evt_1", payforge.EventSubscriptionUpdated, s)).Entitlement
	if e.Plan != "business" || !e.Granted || e.Interval != month || !e.ValidUntil.Equal(periodEnd) {
		t.Fatalf("entitlement = %+v", e)
	}
}

func TestLifecycleInterval(t *testing.T) {
	r := newRig(t)
	s := sub("sub_1", "active", "taskboard/plus/month", "taskboard/business/year")
	r.reader.subs = []payforge.SubscriptionState{s}
	e := *r.handle(t, subEvent("evt_1", payforge.EventSubscriptionUpdated, s)).Entitlement
	if e.Plan != "business" || e.Interval != year {
		t.Fatalf("the interval is another plan's: %+v", e)
	}
}

// scheduleEvent is what Stripe sends about a schedule the portal made: it names
// the customer and nothing of ours.
func scheduleEvent(id string) payforge.Event {
	return payforge.Event{ID: id, Type: "subscription_schedule.updated", Kind: payforge.EventScheduleChanged, CustomerID: "cus_1"}
}

// The events of a downgrade arrive in either order, and the account ends up told
// about it both times.
func TestLifecycleScheduleEventsInAnyOrder(t *testing.T) {
	plain := sub("sub_1", "active", "taskboard/business/month")
	waiting := plain
	waiting.Upcoming = &payforge.UpcomingChange{At: periodEnd, Items: items("taskboard/plus/month")}
	want := payforge.Next{Kind: payforge.NextChanges, At: periodEnd, Plan: "plus", Interval: month}
	updated := subEvent("evt_sub", payforge.EventSubscriptionUpdated, plain)
	for name, events := range map[string][]payforge.Event{
		"schedule last":  {updated, scheduleEvent("evt_sched")},
		"schedule first": {scheduleEvent("evt_sched"), updated},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.store.Link("cus_1", "org-1")
			r.reader.subs = []payforge.SubscriptionState{plain} // the phase is not there yet
			r.handle(t, events[0])
			if e, _ := r.sink.Get("org-1"); e.Next != (payforge.Next{}) {
				t.Fatalf("before the phase: %+v", e.Next)
			}
			r.reader.subs = []payforge.SubscriptionState{waiting}
			if res := r.handle(t, events[1]); res.Outcome != payforge.OutcomeApplied {
				t.Fatalf("result = %+v", res)
			}
			if e, _ := r.sink.Get("org-1"); e.Next != want || e.Plan != "business" {
				t.Fatalf("after the phase: %+v", e)
			}
			if res := r.handle(t, events[1]); res.Outcome != payforge.OutcomeDuplicate {
				t.Fatalf("replay = %+v", res)
			}
		})
	}
}

// Canceling while a downgrade waits drops the downgrade, and undoing that leaves
// nothing set to happen.
func TestLifecycleCancelAfterADowngradeAndUndo(t *testing.T) {
	r := newRig(t)
	s := sub("sub_1", "active", "taskboard/business/month")
	step := func(id string, f func(*payforge.SubscriptionState), want payforge.Next) {
		t.Helper()
		now := s
		f(&now)
		r.reader.subs = []payforge.SubscriptionState{now}
		r.handle(t, subEvent(id, payforge.EventSubscriptionUpdated, now))
		if e, _ := r.sink.Get("org-1"); e.Next != want || e.Plan != "business" {
			t.Fatalf("%s: %+v, want %+v", id, e, want)
		}
	}
	step("evt_1", func(s *payforge.SubscriptionState) {
		s.Upcoming = &payforge.UpcomingChange{At: periodEnd, Items: items("taskboard/plus/month")}
	}, payforge.Next{Kind: payforge.NextChanges, At: periodEnd, Plan: "plus", Interval: month})
	step("evt_2", func(s *payforge.SubscriptionState) { s.CancelAt = periodEnd }, payforge.Next{Kind: payforge.NextEnds, At: periodEnd, Plan: "free"})
	step("evt_3", func(*payforge.SubscriptionState) {}, payforge.Next{})
}

func TestLifecycleScheduleEventsThatCannotApply(t *testing.T) {
	t.Run("without a provider", func(t *testing.T) {
		r := newRig(t)
		r.store.Link("cus_1", "org-1")
		r.l.Provider = nil
		if res := r.handle(t, scheduleEvent("evt_1")); res.Outcome != payforge.OutcomeIgnored {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("no account known yet: not recorded", func(t *testing.T) {
		r := newRig(t)
		if res := r.handle(t, scheduleEvent("evt_1")); res.Outcome != payforge.OutcomeSkipped {
			t.Fatalf("result = %+v", res)
		}
		if seen, _ := r.store.Seen(context.Background(), "evt_1"); seen {
			t.Fatal("recorded, so a redelivery would be lost")
		}
	})
	t.Run("no customer", func(t *testing.T) {
		r := newRig(t)
		ev := scheduleEvent("evt_1")
		ev.CustomerID, ev.Subject = "", "org-1"
		if res := r.handle(t, ev); res.Outcome != payforge.OutcomeSkipped || len(r.sink.History()) != 0 {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("from a connected account", func(t *testing.T) {
		r := newRig(t)
		r.store.Link("cus_1", "org-1")
		ev := scheduleEvent("evt_1")
		ev.Account = "acct_seller"
		if res := r.handle(t, ev); res.Outcome != payforge.OutcomeSkipped || len(r.sink.History()) != 0 {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("the provider fails: retried", func(t *testing.T) {
		r := newRig(t)
		r.store.Link("cus_1", "org-1")
		r.reader.err = errors.New("down")
		if _, err := r.l.Handle(context.Background(), scheduleEvent("evt_1")); err == nil {
			t.Fatal("no error, so it would not be redelivered")
		}
	})
}

// A schedule that cannot be read still applies the plan, and says so.
func TestLifecycleUnknownSchedule(t *testing.T) {
	r := newRig(t)
	s := sub("sub_1", "active", "taskboard/plus/month")
	s.UpcomingUnknown = true
	r.reader.subs = []payforge.SubscriptionState{s}
	e := *r.handle(t, subEvent("evt_1", payforge.EventSubscriptionUpdated, s)).Entitlement
	if !e.NextUnknown || e.Plan != "plus" || !e.Granted || e.Next != (payforge.Next{}) {
		t.Fatalf("entitlement = %+v", e)
	}
}

func TestMemorySinkKeepsNext(t *testing.T) {
	payforgetest.Next(t, func(*testing.T) (payforge.EntitlementSink, func(string) (payforge.Next, bool)) {
		s := payforge.NewMemorySink()
		return s, func(subject string) (payforge.Next, bool) {
			e, ok := s.Get(subject)
			return e.Next, ok
		}
	})
}
