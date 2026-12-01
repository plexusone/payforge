package stripe_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/plexusone/payforge"
	"github.com/plexusone/payforge/stripe"
	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

const (
	nextStart = int64(1796000000)
	nextEnd   = int64(1798600000)
	nextLast  = int64(1801200000)
)

func subObj(extra map[string]any) map[string]any {
	o := map[string]any{"id": "sub_1", "object": "subscription", "status": "active", "cancel_at_period_end": false,
		"items": map[string]any{"object": "list", "data": []any{map[string]any{"id": "si_1", "quantity": 1, "current_period_end": nextEnd,
			"price": map[string]any{"id": "price_big", "lookup_key": "taskboard/business/month"}}}}}
	for k, v := range extra {
		o[k] = v
	}
	return o
}

func phase(start, end int64, price, key string, quantity int) map[string]any {
	return map[string]any{"start_date": start, "end_date": end,
		"items": []any{map[string]any{"quantity": quantity, "price": map[string]any{"id": price, "lookup_key": key}}}}
}

func sched(status, behavior string, phases ...any) map[string]any {
	return map[string]any{"id": "sub_sched_1", "object": "subscription_schedule", "status": status, "end_behavior": behavior,
		"current_phase": map[string]any{"start_date": nextStart, "end_date": nextEnd}, "phases": phases}
}

// A cancellation in Stripe's flexible billing mode is a date, with the flag false.
func TestSubscriptionsReadCancelAt(t *testing.T) {
	f, srv := newFake(t)
	f.subscriptionObjs = []map[string]any{subObj(map[string]any{"cancel_at": nextEnd, "billing_mode": map[string]any{"type": "flexible"}})}
	got, err := newClient(t, load(t, "subscription-tool.json"), srv).Subscriptions(context.Background(), "cus_1")
	if err != nil || len(got) != 1 {
		t.Fatalf("%+v, %v", got, err)
	}
	if got[0].CancelAt.Unix() != nextEnd || got[0].CancelAtPeriodEnd || got[0].Upcoming != nil || got[0].Items[0].Quantity != 1 {
		t.Fatalf("state = %+v", got[0])
	}
	if f.count("GET", "/v1/subscription_schedules/sub_sched_1") != 0 {
		t.Fatal("a schedule was read for a subscription without one")
	}
}

func TestSubscriptionsReadSchedules(t *testing.T) {
	now := phase(nextStart, nextEnd, "price_big", "taskboard/business/month", 1)
	past := phase(nextStart-100, nextStart, "price_old", "taskboard/plus/year", 1)
	down := phase(nextEnd, nextEnd, "price_small", "taskboard/plus/month", 1)
	same := phase(nextEnd, nextLast, "price_big", "taskboard/business/month", 1)
	downLater := phase(nextLast, nextLast+1, "price_small", "taskboard/plus/month", 1)
	for _, tc := range []struct {
		name  string
		sched map[string]any
		at    int64 // 0 when nothing will change
		ends  bool
		key   string
	}{
		{"a downgrade, as the portal makes it", sched("active", "release", now, down), nextEnd, false, "taskboard/plus/month"},
		{"past phases do not count", sched("active", "release", past, now, down), nextEnd, false, "taskboard/plus/month"},
		{"the first phase that differs", sched("active", "release", now, same, downLater), nextLast, false, "taskboard/plus/month"},
		{"a quantity", sched("active", "release", now, phase(nextEnd, nextLast, "price_big", "taskboard/business/month", 3)), nextEnd, false, "taskboard/business/month"},
		{"no later phase, released", sched("active", "release", now), 0, false, ""},
		{"no later phase, canceled", sched("active", "cancel", now), nextEnd, true, ""},
		{"the same until it is canceled", sched("active", "cancel", now, same), nextLast, true, ""},
		{"a released schedule", sched("released", "release", now, down), 0, false, ""},
		{"a canceled schedule", sched("canceled", "cancel", now, down), 0, false, ""},
		{"a completed schedule", sched("completed", "cancel", now), 0, false, ""},
		{"gone since the list", nil, 0, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFake(t)
			f.subscriptionObjs = []map[string]any{subObj(map[string]any{"schedule": "sub_sched_1"})}
			if tc.sched != nil {
				f.schedules["sub_sched_1"] = tc.sched
			}
			got, err := newClient(t, load(t, "subscription-tool.json"), srv).Subscriptions(context.Background(), "cus_1")
			if err != nil || len(got) != 1 || got[0].UpcomingUnknown {
				t.Fatalf("%+v, %v", got, err)
			}
			u := got[0].Upcoming
			if tc.at == 0 {
				if u != nil {
					t.Fatalf("upcoming = %+v, want none", u)
				}
				return
			}
			if u == nil || u.At.Unix() != tc.at || u.Ends != tc.ends {
				t.Fatalf("upcoming = %+v", u)
			}
			if !tc.ends && (len(u.Items) != 1 || u.Items[0].LookupKey != tc.key) {
				t.Fatalf("items = %+v", u.Items)
			}
			if c := f.last("GET", "/v1/subscription_schedules/sub_sched_1"); c.Form["expand[0]"] != "phases.items.price" {
				t.Fatalf("the prices are not expanded: %+v", c.Form)
			}
		})
	}
}

func TestSubscriptionsWhenAScheduleCannotBeRead(t *testing.T) {
	for status, unknown := range map[int]bool{http.StatusForbidden: true, http.StatusBadRequest: false, http.StatusUnauthorized: false} {
		f, srv := newFake(t)
		f.subscriptionObjs = []map[string]any{subObj(map[string]any{"schedule": "sub_sched_1"})}
		f.fail["GET /v1/subscription_schedules/sub_sched_1"] = status
		got, err := newClient(t, load(t, "subscription-tool.json"), srv).Subscriptions(context.Background(), "cus_1")
		if unknown {
			if err != nil || len(got) != 1 || !got[0].UpcomingUnknown || got[0].Status != "active" {
				t.Errorf("%d: %+v, %v", status, got, err)
			}
		} else if err == nil {
			t.Errorf("%d: no error, so the event would not be retried", status)
		}
	}
}

// From Stripe to the sink: a waiting downgrade, as the sandbox showed it.
func TestScheduleEventThroughTheLifecycle(t *testing.T) {
	f, srv := newFake(t)
	f.subscriptionObjs = []map[string]any{subObj(map[string]any{"schedule": "sub_sched_1"})}
	f.schedules["sub_sched_1"] = sched("active", "release", phase(nextStart, nextEnd, "price_big", "taskboard/business/month", 1),
		phase(nextEnd, nextEnd, "price_small", "taskboard/plus/month", 1))
	spec := load(t, "subscription-tool.json")
	store, sink := payforge.NewMemoryStore(), payforge.NewMemorySink()
	store.Link("cus_1", "org-1")
	l := &payforge.Lifecycle{Spec: spec, Store: store, Sink: sink, Provider: newClient(t, spec, srv)}
	body := []byte(`{"id":"evt_1","object":"event","type":"subscription_schedule.updated","created":1796000000,"livemode":false,"data":{"object":{"id":"sub_sched_1","object":"subscription_schedule","customer":"cus_1","subscription":"sub_1","status":"active","metadata":{}}}}`)
	ev, err := wh().Parse(body, sign(body, whSecret, time.Now()))
	if err != nil || ev.Kind != payforge.EventScheduleChanged {
		t.Fatalf("%+v, %v", ev, err)
	}
	if res, err := l.Handle(context.Background(), ev); err != nil || res.Outcome != payforge.OutcomeApplied {
		t.Fatalf("%+v, %v", res, err)
	}
	e, _ := sink.Get("org-1")
	want := payforge.Next{Kind: payforge.NextChanges, At: time.Unix(nextEnd, 0).UTC(), Plan: "plus", Interval: pricingspec.IntervalMonth}
	if e.Next != want || e.Plan != "business" || !e.Granted {
		t.Fatalf("entitlement = %+v", e)
	}
}

func TestWebhookReadsCancelAtAndSchedule(t *testing.T) {
	body := []byte(`{"id":"evt_1","object":"event","type":"customer.subscription.updated","created":1796000000,"livemode":false,"data":{"object":{"id":"sub_1","object":"subscription","customer":"cus_1","status":"active","cancel_at":1798600000,"cancel_at_period_end":false,"schedule":"sub_sched_1","items":{"data":[{"quantity":2,"price":{"id":"price_big","lookup_key":"taskboard/business/month"}}]}}}}`)
	ev, err := wh().Parse(body, sign(body, whSecret, time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	s := ev.Subscription
	if s.CancelAt.Unix() != nextEnd || !s.UpcomingUnknown || s.Items[0].Quantity != 2 {
		t.Fatalf("subscription = %+v", s)
	}
}

func TestWebhookEvents(t *testing.T) {
	plans := stripe.WebhookEvents(load(t, "subscription-tool.json"))
	market := stripe.WebhookEvents(load(t, "marketplace.json"))
	has := func(list []string, e string) bool {
		for _, x := range list {
			if x == e {
				return true
			}
		}
		return false
	}
	for _, e := range []string{"customer.subscription.updated", "subscription_schedule.created", "subscription_schedule.updated",
		"subscription_schedule.released", "subscription_schedule.canceled", "invoice.paid", "checkout.session.completed"} {
		if !has(plans, e) || !has(market, e) {
			t.Errorf("%s is missing", e)
		}
	}
	for _, e := range []string{"account.updated", "charge.refunded", "charge.dispute.created"} {
		if has(plans, e) || !has(market, e) {
			t.Errorf("%s: plans %v, marketplace %v", e, has(plans, e), has(market, e))
		}
	}
	// Every type listed is one the webhook reads.
	for _, e := range market {
		body := []byte(`{"id":"evt_1","object":"event","type":"` + e + `","created":1796000000,"livemode":false,"data":{"object":{"id":"x"}}}`)
		if ev, err := wh().Parse(body, sign(body, whSecret, time.Now())); err != nil || ev.Kind == payforge.EventIgnored {
			t.Errorf("%s is listed and not read: %+v, %v", e, ev, err)
		}
	}
}
