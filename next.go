package payforge

import (
	"time"

	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

// NextKind says what will happen to a subscription.
type NextKind string

const (
	// NextNothing: the subscription renews as it is, or there is none.
	NextNothing NextKind = ""
	// NextEnds: the subscription ends and is not renewed, as when the buyer
	// canceled.
	NextEnds NextKind = "ends"
	// NextChanges: the subscription changes, as when the buyer chose a smaller
	// plan that starts when the paid period ends.
	NextChanges NextKind = "changes"
)

// Next is what is set to happen to the subscription behind an entitlement, to
// tell people. It is information: nothing about it changes what is granted now,
// and what it announces is granted only once the provider's subscription says so.
type Next struct {
	Kind NextKind
	// At is when. It can differ from the end of the paid period, and is zero
	// when the provider did not say.
	At time.Time
	// Plan is the plan the account will be on: the spec's default plan when the
	// subscription ends and no other grants. It is empty when the subscription
	// changes to something the spec does not have, or in a way that is neither
	// its plan nor its interval, so say only that it changes.
	Plan string
	// Interval is how the plan will be billed; empty when Plan is empty or is
	// not billed.
	Interval pricingspec.Interval
}

// UpcomingChange is a change to a subscription that the provider has scheduled.
type UpcomingChange struct {
	At time.Time
	// Ends is true when the subscription ends then. Otherwise Items are what it
	// will hold.
	Ends  bool
	Items []SubscriptionItem
}

// next decides what is set to happen to the account because of c, the
// subscription that grants. others are the account's other subscriptions that
// grant, best first.
func (l *Lifecycle) next(c candidate, others []candidate) Next {
	var n Next
	consider := func(m Next) {
		// The earliest wins, and at the same moment the end does.
		if n.Kind == NextNothing || m.At.Before(n.At) || (m.At.Equal(n.At) && m.Kind == NextEnds) {
			n = m
		}
	}
	if u := c.sub.Upcoming; u != nil {
		if u.Ends {
			consider(Next{Kind: NextEnds, At: u.At})
		} else {
			m := Next{Kind: NextChanges, At: u.At}
			if p, iv, ok := l.planOf(SubscriptionState{Items: u.Items}); ok {
				// The same plan billed the same way is some other change,
				// such as its quantity: leave the plan out rather than
				// announce a change to what they have.
				if p.ID != c.plan.ID || iv != c.interval {
					m.Plan, m.Interval = p.ID, iv
				}
			}
			consider(m)
		}
	}
	switch {
	case !c.sub.CancelAt.IsZero():
		consider(Next{Kind: NextEnds, At: c.sub.CancelAt})
	case c.sub.CancelAtPeriodEnd:
		consider(Next{Kind: NextEnds, At: c.sub.PeriodEnd})
	}
	if n.Kind == NextNothing {
		return n
	}
	// Another subscription that grants as much or more is what the account
	// will be on then.
	if len(others) > 0 {
		o := others[0]
		if p, ok := l.Spec.Plan(n.Plan); n.Kind == NextEnds || (n.Plan != "" && ok && o.rank > l.Spec.TierRank(p.Tier)) {
			if o.plan.ID == c.plan.ID && o.interval == c.interval {
				return Next{}
			}
			n.Plan, n.Interval = o.plan.ID, o.interval
			return n
		}
	}
	if n.Kind == NextEnds {
		n.Plan = l.Spec.PlanOrDefault("").ID
	}
	return n
}
