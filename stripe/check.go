package stripe

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"

	stripesdk "github.com/stripe/stripe-go/v87"
)

// CheckStatus is how one thing a Check looked at stands.
type CheckStatus string

const (
	CheckOK CheckStatus = "ok"
	// CheckWrong needs fixing: Detail says what.
	CheckWrong CheckStatus = "wrong"
	// CheckUnknown could not be read, such as with a restricted key that may
	// not. It is not a failure.
	CheckUnknown CheckStatus = "unknown"
)

// CheckItem is one thing a Check looked at.
type CheckItem struct {
	Name   string
	Status CheckStatus
	Detail string
}

// CheckReport is what a Check found, in a stable order.
type CheckReport struct {
	Mode  Mode
	Items []CheckItem
}

// OK reports whether nothing is wrong. Unknown items do not count.
func (r CheckReport) OK() bool {
	for _, it := range r.Items {
		if it.Status == CheckWrong {
			return false
		}
	}
	return true
}

func (r *CheckReport) add(name string, status CheckStatus, detail string) {
	r.Items = append(r.Items, CheckItem{Name: name, Status: status, Detail: detail})
}

// Check reads the account and reports whether it is set up for the spec: the
// products, prices and portal a sync keeps, what the key may read, and the
// webhook endpoint at webhookURL. It writes nothing, so it cannot tell whether
// the key may write or whether Managed Payments is active; a checkout shows both.
//
// It returns an error only when Stripe cannot be reached or refuses the key.
func (c *Client) Check(ctx context.Context, webhookURL string) (CheckReport, error) {
	r := CheckReport{Mode: c.mode}
	sync, err := c.Sync(ctx, true)
	for _, a := range sync.Actions {
		if a.Kind == SyncUnchanged {
			r.add(a.Key, CheckOK, "")
		} else {
			r.add(a.Key, CheckWrong, fmt.Sprintf("run a sync: %s %s", a.Kind, a.Detail))
		}
	}
	switch {
	case isPermission(err):
		r.add("catalog", CheckWrong, "the key may not read products, prices or the portal's configurations: "+err.Error())
	case isSetup(err):
		r.add("catalog", CheckWrong, err.Error())
	case err != nil:
		return r, err
	}

	one := stripesdk.ListParams{Limit: stripesdk.Int64(1), Single: true}
	read := func(name, without string, list func() error) error {
		switch err := list(); {
		case isPermission(err):
			r.add(name, CheckWrong, "the key may not read them: "+without)
		case err != nil:
			return fmt.Errorf("stripe: read %s: %w", name, err)
		default:
			r.add(name, CheckOK, "")
		}
		return nil
	}
	if err := read("subscriptions", "no payment can change a plan", func() error {
		for _, err := range c.sc.V1Subscriptions.List(ctx, &stripesdk.SubscriptionListParams{ListParams: one}).All(ctx) {
			return err
		}
		return nil
	}); err != nil {
		return r, err
	}
	if err := read("subscription schedules", "a downgrade that waits for the period's end cannot be shown", func() error {
		for _, err := range c.sc.V1SubscriptionSchedules.List(ctx, &stripesdk.SubscriptionScheduleListParams{ListParams: one}).All(ctx) {
			return err
		}
		return nil
	}); err != nil {
		return r, err
	}
	return r, c.checkWebhook(ctx, webhookURL, &r)
}

func (c *Client) checkWebhook(ctx context.Context, webhookURL string, r *CheckReport) error {
	const name = "webhook endpoint"
	u, err := url.Parse(webhookURL)
	if err != nil || u.Host == "" {
		r.add(name, CheckUnknown, "its address is not known")
		return nil
	}
	if isLoopback(canonicalHost(u.Hostname())) {
		r.add(name, CheckUnknown, webhookURL+" is on this machine: events arrive only while stripe listen forwards them")
		return nil
	}
	var found *stripesdk.WebhookEndpoint
	params := &stripesdk.WebhookEndpointListParams{}
	params.Limit = stripesdk.Int64(100)
	for e, err := range c.sc.V1WebhookEndpoints.List(ctx, params).All(ctx) {
		if isPermission(err) {
			r.add(name, CheckUnknown, "the key may not read webhook endpoints")
			return nil
		}
		if err != nil {
			return fmt.Errorf("stripe: list webhook endpoints: %w", err)
		}
		// A disabled endpoint left beside its replacement is not the one in use.
		if e.URL == webhookURL && (found == nil || found.Status != "enabled") {
			found = e
		}
	}
	switch {
	case found == nil:
		r.add(name, CheckWrong, "none is registered for "+webhookURL)
	case found.Status != "enabled":
		r.add(name, CheckWrong, "it is "+found.Status)
	default:
		have := map[string]bool{}
		for _, e := range found.EnabledEvents {
			have[e] = true
		}
		var missing []string
		for _, e := range WebhookEvents(c.spec) {
			if !have["*"] && !have[e] {
				missing = append(missing, e)
			}
		}
		sort.Strings(missing)
		if len(missing) > 0 {
			r.add(name, CheckWrong, "it is not subscribed to "+strings.Join(missing, ", "))
		} else {
			r.add(name, CheckOK, "")
		}
	}
	return nil
}
