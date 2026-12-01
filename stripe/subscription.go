package stripe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	stripesdk "github.com/stripe/stripe-go/v87"

	"github.com/plexusone/payforge"
)

var _ payforge.SubscriptionReader = (*Client)(nil)

// Subscriptions returns a customer's subscriptions that have not ended. It is
// what the lifecycle reads to decide an account's plan from Stripe's state, not
// from the order webhooks arrived in.
//
// A subscription with a schedule, such as a downgrade waiting for the end of the
// period, has the schedule read too. When the key may not read schedules, the
// subscription is returned with UpcomingUnknown set, so a missing permission
// costs an announcement and never the account's access. Any other failure is
// returned, for the event to be retried.
func (c *Client) Subscriptions(ctx context.Context, customerID string) ([]payforge.SubscriptionState, error) {
	if customerID == "" {
		return nil, fmt.Errorf("%w: no customer", payforge.ErrInvalidSubject)
	}
	var out []payforge.SubscriptionState
	for sub, err := range c.sc.V1Subscriptions.List(ctx, &stripesdk.SubscriptionListParams{
		Customer: stripesdk.String(customerID),
	}).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("stripe: list subscriptions: %w", err)
		}
		s := state(sub)
		if sub.Schedule != nil && sub.Schedule.ID != "" {
			s.Upcoming, err = c.upcoming(ctx, sub.Schedule.ID, s.Items)
			switch {
			case isPermission(err):
				s.UpcomingUnknown = true
			case err != nil:
				return nil, err
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func state(sub *stripesdk.Subscription) payforge.SubscriptionState {
	s := payforge.SubscriptionState{
		ID: sub.ID, Status: string(sub.Status), CancelAtPeriodEnd: sub.CancelAtPeriodEnd,
		CancelAt: unix(sub.CancelAt), TrialEnd: unix(sub.TrialEnd),
	}
	if len(sub.Metadata) > 0 {
		s.Metadata = make(map[string]string, len(sub.Metadata))
		for k, v := range sub.Metadata {
			s.Metadata[k] = v
		}
	}
	if sub.Items == nil {
		return s
	}
	var end time.Time
	for _, it := range sub.Items.Data {
		s.Items = append(s.Items, itemOf(it.Price, it.Quantity))
		if t := unix(it.CurrentPeriodEnd); t.After(end) {
			end = t
		}
	}
	s.PeriodEnd = end
	return s
}

func itemOf(p *stripesdk.Price, quantity int64) payforge.SubscriptionItem {
	it := payforge.SubscriptionItem{Quantity: quantity}
	if p != nil {
		it.PriceID, it.LookupKey = p.ID, p.LookupKey
	}
	return it
}

// upcoming reads the first change a schedule will make to a subscription that
// now holds items, or nil when it will make none.
func (c *Client) upcoming(ctx context.Context, scheduleID string, items []payforge.SubscriptionItem) (*payforge.UpcomingChange, error) {
	params := &stripesdk.SubscriptionScheduleRetrieveParams{}
	// A phase's prices are IDs unless expanded, and the lookup key names the plan.
	params.AddExpand("phases.items.price")
	sched, err := c.sc.V1SubscriptionSchedules.Retrieve(ctx, scheduleID, params)
	if isMissing(err) {
		return nil, nil // gone since the subscription was listed
	}
	if err != nil {
		return nil, fmt.Errorf("stripe: read subscription schedule: %w", err)
	}
	if sched.Status != stripesdk.SubscriptionScheduleStatusActive || sched.CurrentPhase == nil {
		return nil, nil // a released, canceled or completed schedule changes nothing more
	}
	now := fingerprint(items)
	end := sched.CurrentPhase.EndDate
	for _, p := range sched.Phases {
		if p == nil || p.StartDate < sched.CurrentPhase.EndDate {
			continue // past, or the phase it is in
		}
		if p.EndDate > end {
			end = p.EndDate
		}
		var later []payforge.SubscriptionItem
		for _, it := range p.Items {
			if it != nil {
				later = append(later, itemOf(it.Price, it.Quantity))
			}
		}
		if fingerprint(later) != now {
			return &payforge.UpcomingChange{At: unix(p.StartDate), Items: later}, nil
		}
	}
	if sched.EndBehavior == stripesdk.SubscriptionScheduleEndBehaviorCancel {
		return &payforge.UpcomingChange{At: unix(end), Ends: true}, nil
	}
	return nil, nil
}

// fingerprint is the same for the same prices and quantities in any order.
func fingerprint(items []payforge.SubscriptionItem) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, it.PriceID+"x"+strconv.FormatInt(it.Quantity, 10))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// isPermission reports whether Stripe refused a request because the key, such as
// a restricted key, may not make it.
func isPermission(err error) bool {
	var se *stripesdk.Error
	return errors.As(err, &se) && se.HTTPStatusCode == http.StatusForbidden
}
