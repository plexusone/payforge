package stripe

import (
	"sort"
	"strings"

	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

// WebhookEvents are the event types a webhook endpoint of the platform's own
// account subscribes to for a spec, sorted. Subscriptions need theirs; refunds
// and disputes are added for a spec that sells one-time products, and
// account.updated for one with sellers. They are the types Webhook reads, so an
// endpoint subscribed to them misses nothing.
func WebhookEvents(spec *pricingspec.Spec) []string {
	sellers := spec != nil && (spec.Marketplace != nil || hasSellerSet(spec))
	products := spec != nil && len(spec.Products) > 0
	var out []string
	for t := range kinds {
		switch {
		case strings.HasPrefix(t, "account."):
			if !sellers {
				continue
			}
		case strings.HasPrefix(t, "charge."):
			if !products && !sellers {
				continue
			}
		}
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
