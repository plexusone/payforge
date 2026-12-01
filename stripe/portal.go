package stripe

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"

	stripesdk "github.com/stripe/stripe-go/v87"

	"github.com/plexusone/payforge"
	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

// Portal is what the customer portal says. What it allows follows from the spec.
type Portal struct {
	// Headline is shown in the portal, such as "Manage your Taskboard plan".
	Headline string
	// PrivacyPolicyURL and TermsURL are linked from the portal. They are https.
	PrivacyPolicyURL string
	TermsURL         string
	// Dashboard leaves the portal to the account's settings in the Stripe
	// dashboard: a sync makes no configuration, and a session uses the account's
	// default one.
	Dashboard bool
}

// Errors of the portal's configuration.
var (
	// ErrPortal means Config.Portal is not usable.
	ErrPortal = errors.New("stripe: portal")
	// ErrPortalDuplicate means the account has more than one active portal
	// configuration for the app. Deactivate all but one.
	ErrPortalDuplicate = errors.New("stripe: more than one portal configuration for the app")
)

// maxPortalProducts is how many products Stripe lets the portal offer.
const maxPortalProducts = 10

func checkPortal(p Portal) error {
	for _, raw := range []string{p.PrivacyPolicyURL, p.TermsURL} {
		if raw == "" {
			continue
		}
		if u, err := url.Parse(raw); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return fmt.Errorf("%w: %q is not an https address", ErrPortal, raw)
		}
	}
	return nil
}

// portalProduct is a product the portal offers, with its prices' IDs.
type portalProduct struct {
	id     string
	prices []string
}

// portalPlans are the products buyers can switch between, from the prices'
// IDs by lookup key. A plan that is not self-serve is arranged by hand, so the
// portal never offers it. A price that does not exist yet, in a dry run, has an
// empty ID.
func (c *Client) portalPlans(prices map[string]string) ([]portalProduct, error) {
	var out []portalProduct
	for _, p := range c.spec.Plans {
		if !p.SelfServe || len(p.Prices) == 0 {
			continue
		}
		pp := portalProduct{id: ProductID(c.spec.App + "/" + p.ID)}
		for _, pr := range p.Prices {
			pp.prices = append(pp.prices, prices[payforge.PlanLookupKey(c.spec.App, p.ID, pr.Interval)])
		}
		sort.Strings(pp.prices)
		out = append(out, pp)
	}
	if len(out) > maxPortalProducts {
		return nil, fmt.Errorf("%w: the spec sells %d plans and Stripe's portal offers at most %d: set Config.Portal.Dashboard", ErrPortal, len(out), maxPortalProducts)
	}
	return out, nil
}

// portalConfigs are the app's portal configurations, active or not.
func (c *Client) portalConfigs(ctx context.Context, active bool) ([]*stripesdk.BillingPortalConfiguration, error) {
	var out []*stripesdk.BillingPortalConfiguration
	params := &stripesdk.BillingPortalConfigurationListParams{Active: stripesdk.Bool(active)}
	params.Limit = stripesdk.Int64(100)
	// The products are left out unless they are asked for.
	params.AddExpand("data.features.subscription_update.products")
	for cfg, err := range c.sc.V1BillingPortalConfigurations.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("stripe: list portal configurations: %w", err)
		}
		if cfg.Metadata[payforge.MetaApp] == c.spec.App {
			out = append(out, cfg)
		}
	}
	return out, nil
}

// portalConfig finds the app's active portal configuration, nil without one.
func (c *Client) portalConfig(ctx context.Context) (*stripesdk.BillingPortalConfiguration, error) {
	list, err := c.portalConfigs(ctx, true)
	switch {
	case err != nil || len(list) == 0:
		return nil, err
	case len(list) > 1:
		return nil, fmt.Errorf("%w: %s and %s", ErrPortalDuplicate, list[0].ID, list[1].ID)
	}
	return list[0], nil
}

// portalSettings are a configuration's settings, by name, as sync compares them.
type portalSettings map[string]string

const (
	portalHeadline = "headline"
	portalPrivacy  = "privacy policy"
	portalTerms    = "terms"
	portalPlansKey = "plans"
)

// The choices sync makes for every app.
var (
	portalCustomerUpdates = []string{"address", "name", "tax_id"}
	portalAtPeriodEnd     = []string{"decreasing_item_amount", "shortening_interval"}
)

func (c *Client) wantPortal(plans []portalProduct) portalSettings {
	w := portalSettings{
		portalHeadline: c.portal.Headline, portalPrivacy: c.portal.PrivacyPolicyURL, portalTerms: c.portal.TermsURL,
		"customer details": "true " + strings.Join(portalCustomerUpdates, " "), "invoice history": "true",
		"payment methods": "true", "cancel": "true at_period_end", "pause": "false",
		"switch plans": "true price", "proration": "always_invoice",
		"at period end": strings.Join(portalAtPeriodEnd, " "),
	}
	w[portalPlansKey] = describePlans(plans)
	return w
}

func describePlans(plans []portalProduct) string {
	parts := make([]string, 0, len(plans))
	for _, p := range plans {
		prices := append([]string(nil), p.prices...)
		sort.Strings(prices)
		parts = append(parts, p.id+"="+strings.Join(prices, "+"))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

func havePortal(cfg *stripesdk.BillingPortalConfiguration) portalSettings {
	h := portalSettings{"customer details": "false", "invoice history": "false", "payment methods": "false",
		"cancel": "false", "pause": "false", "switch plans": "false"}
	if b := cfg.BusinessProfile; b != nil {
		h[portalHeadline], h[portalPrivacy], h[portalTerms] = b.Headline, b.PrivacyPolicyURL, b.TermsOfServiceURL
	}
	f := cfg.Features
	if f == nil {
		return h
	}
	if u := f.CustomerUpdate; u != nil && u.Enabled {
		h["customer details"] = "true " + joined(u.AllowedUpdates)
	}
	if f.InvoiceHistory != nil {
		h["invoice history"] = fmt.Sprint(f.InvoiceHistory.Enabled)
	}
	if f.PaymentMethodUpdate != nil {
		h["payment methods"] = fmt.Sprint(f.PaymentMethodUpdate.Enabled)
	}
	if f.SubscriptionCancel != nil && f.SubscriptionCancel.Enabled {
		h["cancel"] = "true " + string(f.SubscriptionCancel.Mode)
	}
	if f.SubscriptionPause != nil {
		h["pause"] = fmt.Sprint(f.SubscriptionPause.Enabled)
	}
	if u := f.SubscriptionUpdate; u != nil && u.Enabled {
		h["switch plans"] = "true " + joined(u.DefaultAllowedUpdates)
		h["proration"] = string(u.ProrationBehavior)
		if u.ScheduleAtPeriodEnd != nil {
			var types []string
			for _, cond := range u.ScheduleAtPeriodEnd.Conditions {
				types = append(types, string(cond.Type))
			}
			sort.Strings(types)
			h["at period end"] = strings.Join(types, " ")
		}
		plans := make([]portalProduct, 0, len(u.Products))
		for _, p := range u.Products {
			id := p.Product
			if p.AdjustableQuantity != nil && p.AdjustableQuantity.Enabled {
				id += " (quantity can change)"
			}
			plans = append(plans, portalProduct{id: id, prices: p.Prices})
		}
		h[portalPlansKey] = describePlans(plans)
	}
	return h
}

func joined[T ~string](list []T) string {
	parts := make([]string, 0, len(list))
	for _, v := range list {
		parts = append(parts, string(v))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// syncPortal makes the app's portal configuration what the spec and Config.Portal
// describe. The configuration is the app's own, so apps that share an account
// do not change each other's, and the account's default is left alone.
func (c *Client) syncPortal(ctx context.Context, prices map[string]string, dryRun bool, r *SyncReport) error {
	if c.portal.Dashboard {
		return nil
	}
	plans, err := c.portalPlans(prices)
	if err != nil {
		return err
	}
	if len(plans) == 0 {
		return nil // nothing to subscribe to, so no portal
	}
	have, err := c.portalConfig(ctx)
	if err != nil {
		return err
	}
	key := c.spec.App + " portal"
	want := c.wantPortal(plans)
	if have == nil {
		r.Actions = append(r.Actions, SyncAction{Kind: SyncCreatePortal, Key: key, Detail: fmt.Sprintf("%d plans", len(plans))})
		if dryRun {
			return nil
		}
		// The configurations that were deactivated are part of the idempotency
		// key: without them, making one again inside a day would replay the
		// first creation and leave the app without an active one.
		gone, err := c.portalConfigs(ctx, false)
		if err != nil {
			return err
		}
		parts := []string{c.spec.App}
		for _, name := range slices.Sorted(maps.Keys(want)) {
			parts = append(parts, name, want[name])
		}
		for _, cfg := range gone {
			parts = append(parts, cfg.ID)
		}
		params := c.portalCreate(plans)
		params.SetIdempotencyKey(idemKey("portal", parts...))
		if _, err := c.sc.V1BillingPortalConfigurations.Create(ctx, params); err != nil {
			return fmt.Errorf("stripe: create portal configuration: %w", err)
		}
		return nil
	}
	got := havePortal(have)
	var differ []string
	for name, v := range want {
		if got[name] != v {
			differ = append(differ, fmt.Sprintf("%s %q to %q", name, got[name], v))
		}
	}
	if len(differ) == 0 {
		r.Actions = append(r.Actions, SyncAction{Kind: SyncUnchanged, Key: key})
		return nil
	}
	sort.Strings(differ)
	r.Actions = append(r.Actions, SyncAction{Kind: SyncUpdatePortal, Key: key, Detail: strings.Join(differ, ", ")})
	if dryRun {
		return nil
	}
	if _, err := c.sc.V1BillingPortalConfigurations.Update(ctx, have.ID, c.portalUpdate(plans)); err != nil {
		return fmt.Errorf("stripe: update portal configuration: %w", err)
	}
	return nil
}

func (c *Client) portalCreate(plans []portalProduct) *stripesdk.BillingPortalConfigurationCreateParams {
	upd := &stripesdk.BillingPortalConfigurationCreateFeaturesSubscriptionUpdateParams{
		Enabled: stripesdk.Bool(true), DefaultAllowedUpdates: stripesdk.StringSlice([]string{"price"}),
		ProrationBehavior:   stripesdk.String("always_invoice"),
		ScheduleAtPeriodEnd: &stripesdk.BillingPortalConfigurationCreateFeaturesSubscriptionUpdateScheduleAtPeriodEndParams{},
	}
	for _, t := range portalAtPeriodEnd {
		upd.ScheduleAtPeriodEnd.Conditions = append(upd.ScheduleAtPeriodEnd.Conditions,
			&stripesdk.BillingPortalConfigurationCreateFeaturesSubscriptionUpdateScheduleAtPeriodEndConditionParams{Type: stripesdk.String(t)})
	}
	for _, p := range plans {
		upd.Products = append(upd.Products, &stripesdk.BillingPortalConfigurationCreateFeaturesSubscriptionUpdateProductParams{
			Product: stripesdk.String(p.id), Prices: stripesdk.StringSlice(p.prices),
			AdjustableQuantity: &stripesdk.BillingPortalConfigurationCreateFeaturesSubscriptionUpdateProductAdjustableQuantityParams{Enabled: stripesdk.Bool(false)}})
	}
	params := &stripesdk.BillingPortalConfigurationCreateParams{
		Metadata: map[string]string{payforge.MetaApp: c.spec.App},
		Name:     stripesdk.String(c.spec.App),
		Features: &stripesdk.BillingPortalConfigurationCreateFeaturesParams{
			CustomerUpdate: &stripesdk.BillingPortalConfigurationCreateFeaturesCustomerUpdateParams{
				Enabled: stripesdk.Bool(true), AllowedUpdates: stripesdk.StringSlice(portalCustomerUpdates)},
			InvoiceHistory:      &stripesdk.BillingPortalConfigurationCreateFeaturesInvoiceHistoryParams{Enabled: stripesdk.Bool(true)},
			PaymentMethodUpdate: &stripesdk.BillingPortalConfigurationCreateFeaturesPaymentMethodUpdateParams{Enabled: stripesdk.Bool(true)},
			SubscriptionCancel: &stripesdk.BillingPortalConfigurationCreateFeaturesSubscriptionCancelParams{
				Enabled: stripesdk.Bool(true), Mode: stripesdk.String("at_period_end")},
			SubscriptionUpdate: upd,
		},
	}
	bp := &stripesdk.BillingPortalConfigurationCreateBusinessProfileParams{}
	if c.portal.Headline != "" {
		bp.Headline = stripesdk.String(c.portal.Headline)
	}
	if c.portal.PrivacyPolicyURL != "" {
		bp.PrivacyPolicyURL = stripesdk.String(c.portal.PrivacyPolicyURL)
	}
	if c.portal.TermsURL != "" {
		bp.TermsOfServiceURL = stripesdk.String(c.portal.TermsURL)
	}
	if c.portal.Headline+c.portal.PrivacyPolicyURL+c.portal.TermsURL != "" {
		params.BusinessProfile = bp
	}
	return params
}

// portalUpdate states every setting, so one changed in the dashboard goes back.
func (c *Client) portalUpdate(plans []portalProduct) *stripesdk.BillingPortalConfigurationUpdateParams {
	upd := &stripesdk.BillingPortalConfigurationUpdateFeaturesSubscriptionUpdateParams{
		Enabled: stripesdk.Bool(true), DefaultAllowedUpdates: stripesdk.StringSlice([]string{"price"}),
		ProrationBehavior:   stripesdk.String("always_invoice"),
		ScheduleAtPeriodEnd: &stripesdk.BillingPortalConfigurationUpdateFeaturesSubscriptionUpdateScheduleAtPeriodEndParams{},
	}
	for _, t := range portalAtPeriodEnd {
		upd.ScheduleAtPeriodEnd.Conditions = append(upd.ScheduleAtPeriodEnd.Conditions,
			&stripesdk.BillingPortalConfigurationUpdateFeaturesSubscriptionUpdateScheduleAtPeriodEndConditionParams{Type: stripesdk.String(t)})
	}
	for _, p := range plans {
		upd.Products = append(upd.Products, &stripesdk.BillingPortalConfigurationUpdateFeaturesSubscriptionUpdateProductParams{
			Product: stripesdk.String(p.id), Prices: stripesdk.StringSlice(p.prices),
			AdjustableQuantity: &stripesdk.BillingPortalConfigurationUpdateFeaturesSubscriptionUpdateProductAdjustableQuantityParams{Enabled: stripesdk.Bool(false)}})
	}
	bp := &stripesdk.BillingPortalConfigurationUpdateBusinessProfileParams{}
	set := func(v string, field **string, unset stripesdk.BillingPortalConfigurationUpdateBusinessProfileParamsUnsetField) {
		if v != "" {
			*field = stripesdk.String(v)
			return
		}
		bp.AddUnsetField(unset)
	}
	set(c.portal.Headline, &bp.Headline, stripesdk.BillingPortalConfigurationUpdateBusinessProfileParamsUnsetFieldHeadline)
	set(c.portal.PrivacyPolicyURL, &bp.PrivacyPolicyURL, stripesdk.BillingPortalConfigurationUpdateBusinessProfileParamsUnsetFieldPrivacyPolicyURL)
	set(c.portal.TermsURL, &bp.TermsOfServiceURL, stripesdk.BillingPortalConfigurationUpdateBusinessProfileParamsUnsetFieldTermsOfServiceURL)
	return &stripesdk.BillingPortalConfigurationUpdateParams{
		BusinessProfile: bp,
		Features: &stripesdk.BillingPortalConfigurationUpdateFeaturesParams{
			CustomerUpdate: &stripesdk.BillingPortalConfigurationUpdateFeaturesCustomerUpdateParams{
				Enabled: stripesdk.Bool(true), AllowedUpdates: stripesdk.StringSlice(portalCustomerUpdates)},
			InvoiceHistory:      &stripesdk.BillingPortalConfigurationUpdateFeaturesInvoiceHistoryParams{Enabled: stripesdk.Bool(true)},
			PaymentMethodUpdate: &stripesdk.BillingPortalConfigurationUpdateFeaturesPaymentMethodUpdateParams{Enabled: stripesdk.Bool(true)},
			SubscriptionCancel: &stripesdk.BillingPortalConfigurationUpdateFeaturesSubscriptionCancelParams{
				Enabled: stripesdk.Bool(true), Mode: stripesdk.String("at_period_end")},
			SubscriptionPause:  &stripesdk.BillingPortalConfigurationUpdateFeaturesSubscriptionPauseParams{Enabled: stripesdk.Bool(false)},
			SubscriptionUpdate: upd,
		},
	}
}

// portalConfigID is the app's portal configuration for a session, empty to use
// the account's default: when the portal is the dashboard's, before the first
// sync, and when the key may not list configurations. One that was found is
// remembered until a session with it fails.
func (c *Client) portalConfigID(ctx context.Context) (string, error) {
	if c.portal.Dashboard || !sellsPlans(c.spec) {
		return "", nil
	}
	c.portalMu.Lock()
	id := c.portalID
	c.portalMu.Unlock()
	if id != "" {
		return id, nil
	}
	cfg, err := c.portalConfig(ctx)
	if isPermission(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if cfg == nil {
		return "", nil
	}
	c.portalMu.Lock()
	c.portalID = cfg.ID
	c.portalMu.Unlock()
	return cfg.ID, nil
}

// forgetPortal drops a remembered configuration, unless another replaced it.
func (c *Client) forgetPortal(id string) {
	c.portalMu.Lock()
	defer c.portalMu.Unlock()
	if c.portalID == id {
		c.portalID = ""
	}
}

func sellsPlans(spec *pricingspec.Spec) bool {
	for _, p := range spec.Plans {
		if p.SelfServe && len(p.Prices) > 0 {
			return true
		}
	}
	return false
}
