package stripe_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/plexusone/payforge/stripe"
	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

const portalConfigs = "/v1/billing_portal/configurations"

func portalClient(t *testing.T, spec *pricingspec.Spec, srv *httptest.Server, p stripe.Portal) *stripe.Client {
	t.Helper()
	c, err := stripe.New(spec, stripe.Config{SecretKey: secretKey, APIURL: srv.URL, AllowedURLHosts: testHosts, Seller: stripe.SellerSelf, Portal: p})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// portalAction is the report's last step, which is the portal's.
func portalAction(t *testing.T, c *stripe.Client, dryRun bool) stripe.SyncAction {
	t.Helper()
	r, err := c.Sync(context.Background(), dryRun)
	if err != nil {
		t.Fatal(err)
	}
	a := r.Actions[len(r.Actions)-1]
	if a.Key != "taskboard portal" {
		t.Fatalf("the last step is %+v", a)
	}
	return a
}

func TestSyncCreatesThePortal(t *testing.T) {
	f, srv := newFake(t)
	// Another app's, and the account's default: neither is touched.
	f.portals = []map[string]any{
		{"id": "bpc_default", "object": "billing_portal.configuration", "active": true, "is_default": true},
		{"id": "bpc_other", "object": "billing_portal.configuration", "active": true, "metadata": map[string]any{"payforge_app": "other"}},
	}
	c := portalClient(t, load(t, "subscription-tool.json"), srv, stripe.Portal{Headline: "Manage your Taskboard plan", TermsURL: "https://example.com/terms"})

	if a := portalAction(t, c, true); a.Kind != stripe.SyncCreatePortal || f.count("POST", portalConfigs) != 0 {
		t.Fatalf("dry run: %+v", a)
	}
	if a := portalAction(t, c, false); a.Kind != stripe.SyncCreatePortal {
		t.Fatalf("sync: %+v", a)
	}
	form := f.last("POST", portalConfigs).Form
	u := "features[subscription_update]"
	for k, want := range map[string]string{
		"metadata[payforge_app]":                            "taskboard",
		"business_profile[headline]":                        "Manage your Taskboard plan",
		"business_profile[terms_of_service_url]":            "https://example.com/terms",
		u + "[enabled]":                                     "true",
		u + "[default_allowed_updates][0]":                  "price",
		u + "[proration_behavior]":                          "always_invoice",
		u + "[schedule_at_period_end][conditions][0][type]": "decreasing_item_amount",
		u + "[schedule_at_period_end][conditions][1][type]": "shortening_interval",
		u + "[products][0][product]":                        "payforge_taskboard_plus",
		u + "[products][1][product]":                        "payforge_taskboard_business",
		"features[subscription_cancel][enabled]":            "true",
		"features[subscription_cancel][mode]":               "at_period_end",
		"features[payment_method_update][enabled]":          "true",
		"features[invoice_history][enabled]":                "true",
	} {
		if form[k] != want {
			t.Errorf("%s = %q, want %q", k, form[k], want)
		}
	}
	for k := range form {
		if strings.Contains(k, "enterprise") || k == "business_profile[privacy_policy_url]" {
			t.Errorf("unexpected %s", k)
		}
	}
	for _, p := range f.portals[:2] {
		if p["features"] != nil {
			t.Errorf("%s was changed", p["id"])
		}
	}
	// The same account, read back: nothing to do.
	if a := portalAction(t, c, true); a.Kind != stripe.SyncUnchanged {
		t.Fatalf("again: %+v", a)
	}
	if a := portalAction(t, c, false); a.Kind != stripe.SyncUnchanged || f.count("POST", portalConfigs) != 1 {
		t.Fatalf("again: %+v", a)
	}
}

func TestSyncRepairsThePortal(t *testing.T) {
	setup := func(t *testing.T) (*fake, *httptest.Server) {
		f, srv := newFake(t)
		portalAction(t, portalClient(t, load(t, "subscription-tool.json"), srv, stripe.Portal{Headline: "Old"}), false)
		return f, srv
	}
	feature := func(f *fake, name string) map[string]any {
		feats, _ := f.portals[0]["features"].(map[string]any)
		m, ok := feats[name].(map[string]any)
		if !ok {
			t.Fatalf("no feature %s in %+v", name, f.portals[0])
		}
		return m
	}
	same := stripe.Portal{Headline: "Old"}
	for _, tc := range []struct {
		name, detail string
		portal       stripe.Portal
		change       func(*fake)
	}{
		{"a new headline", "headline", stripe.Portal{Headline: "New"}, func(*fake) {}},
		{"a headline taken away", "headline", stripe.Portal{}, func(*fake) {}},
		{"a policy", "privacy policy", stripe.Portal{Headline: "Old", PrivacyPolicyURL: "https://example.com/privacy"}, func(*fake) {}},
		{"canceling at once, by hand", "cancel", same, func(f *fake) { feature(f, "subscription_cancel")["mode"] = "immediately" }},
		{"canceling turned off", "cancel", same, func(f *fake) { feature(f, "subscription_cancel")["enabled"] = false }},
		{"pausing turned on", "pause", same, func(f *fake) {
			feats, _ := f.portals[0]["features"].(map[string]any)
			feats["subscription_pause"] = map[string]any{"enabled": true}
		}},
		{"an upgrade billed later", "proration", same, func(f *fake) { feature(f, "subscription_update")["proration_behavior"] = "create_prorations" }},
		{"downgrades at once", "at period end", same, func(f *fake) { delete(feature(f, "subscription_update"), "schedule_at_period_end") }},
		{"quantities allowed", "plans", same, func(f *fake) {
			products, _ := feature(f, "subscription_update")["products"].(map[string]any)
			p, _ := products["0"].(map[string]any)
			p["adjustable_quantity"] = map[string]any{"enabled": true}
		}},
		{"a plan no longer offered", "plans", same, func(f *fake) {
			products, _ := feature(f, "subscription_update")["products"].(map[string]any)
			delete(products, "1")
		}},
		{"a price replaced", "plans", same, func(f *fake) { f.priceObjs["taskboard/plus/month"]["unit_amount"] = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := setup(t)
			tc.change(f)
			c := portalClient(t, load(t, "subscription-tool.json"), srv, tc.portal)
			if a := portalAction(t, c, true); a.Kind != stripe.SyncUpdatePortal || !strings.HasPrefix(a.Detail, tc.detail+" ") || f.count("POST", portalConfigs+"/bpc_1") != 0 {
				t.Fatalf("dry run: %+v", a)
			}
			if a := portalAction(t, c, false); a.Kind != stripe.SyncUpdatePortal || !strings.HasPrefix(a.Detail, tc.detail+" ") {
				t.Fatalf("sync: %+v", a)
			}
			if a := portalAction(t, c, true); a.Kind != stripe.SyncUnchanged {
				t.Fatalf("after: %+v", a)
			}
			if len(f.portals) != 1 {
				t.Fatalf("%d configurations", len(f.portals))
			}
		})
	}
}

// A portal that was deactivated is made again, within the day that Stripe would
// replay the first creation, and more than once.
func TestSyncMakesADeactivatedPortalAgain(t *testing.T) {
	f, srv := newFake(t)
	c := portalClient(t, load(t, "subscription-tool.json"), srv, stripe.Portal{})
	for n := 1; n <= 3; n++ {
		if a := portalAction(t, c, false); a.Kind != stripe.SyncCreatePortal || len(f.portals) != n {
			t.Fatalf("%d: %+v, %d configurations", n, a, len(f.portals))
		}
		if a := portalAction(t, c, true); a.Kind != stripe.SyncUnchanged {
			t.Fatalf("%d, after: %+v", n, a)
		}
		f.portals[n-1]["active"] = false
	}
}

// Two syncs at once make one portal: the second replays the first's creation.
func TestSyncPortalCreationIsIdempotent(t *testing.T) {
	f, srv := newFake(t)
	spec := load(t, "subscription-tool.json")
	portalAction(t, portalClient(t, spec, srv, stripe.Portal{}), false)
	first := f.last("POST", portalConfigs)
	f.portals = nil // the second listed before the first had created
	portalAction(t, portalClient(t, spec, srv, stripe.Portal{}), false)
	if again := f.last("POST", portalConfigs); first.IdemKey == "" || again.IdemKey != first.IdemKey || len(f.portals) != 0 {
		t.Fatalf("keys %q and %q, %d configurations", first.IdemKey, again.IdemKey, len(f.portals))
	}
}

func TestSyncPortalRefusals(t *testing.T) {
	spec := load(t, "subscription-tool.json")
	t.Run("two for the app", func(t *testing.T) {
		f, srv := newFake(t)
		for _, id := range []string{"bpc_1", "bpc_2"} {
			f.portals = append(f.portals, map[string]any{"id": id, "active": true, "metadata": map[string]any{"payforge_app": "taskboard"}})
		}
		c := portalClient(t, spec, srv, stripe.Portal{})
		if _, err := c.Sync(context.Background(), false); !errors.Is(err, stripe.ErrPortalDuplicate) {
			t.Fatalf("err = %v", err)
		}
		// One that was deactivated does not count.
		f.portals[0]["active"] = false
		if a := portalAction(t, c, true); a.Kind != stripe.SyncUpdatePortal {
			t.Fatalf("%+v", a)
		}
	})
	t.Run("more plans than the portal offers", func(t *testing.T) {
		_, srv := newFake(t)
		many := *spec
		many.Plans = append([]pricingspec.Plan(nil), spec.Plans...)
		plus, _ := spec.Plan("plus")
		for i := 0; i < 10; i++ {
			p := plus
			p.ID = "plus" + string(rune('a'+i))
			many.Plans = append(many.Plans, p)
		}
		if _, err := portalClient(t, &many, srv, stripe.Portal{}).Sync(context.Background(), true); !errors.Is(err, stripe.ErrPortal) {
			t.Fatalf("err = %v", err)
		}
		if _, err := portalClient(t, &many, srv, stripe.Portal{Dashboard: true}).Sync(context.Background(), true); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a plan that is not self-serve is not offered", func(t *testing.T) {
		f, srv := newFake(t)
		arranged := *spec
		arranged.Plans = append([]pricingspec.Plan(nil), spec.Plans...)
		for i := range arranged.Plans {
			if arranged.Plans[i].ID == "business" {
				arranged.Plans[i].SelfServe = false
			}
		}
		portalAction(t, portalClient(t, &arranged, srv, stripe.Portal{}), false)
		for k, v := range f.last("POST", portalConfigs).Form {
			if strings.Contains(v, "business") {
				t.Errorf("%s = %s", k, v)
			}
		}
	})
	t.Run("addresses", func(t *testing.T) {
		for _, u := range []string{"http://example.com/p", "/privacy", "javascript:alert(1)", "https://user:pw@example.com/"} {
			for _, p := range []stripe.Portal{{PrivacyPolicyURL: u}, {TermsURL: u}} {
				if _, err := stripe.New(spec, stripe.Config{SecretKey: secretKey, Seller: stripe.SellerSelf, Portal: p}); !errors.Is(err, stripe.ErrPortal) {
					t.Errorf("%+v: %v", p, err)
				}
			}
		}
	})
	t.Run("the dashboard's", func(t *testing.T) {
		f, srv := newFake(t)
		if _, err := portalClient(t, spec, srv, stripe.Portal{Dashboard: true}).Sync(context.Background(), false); err != nil {
			t.Fatal(err)
		}
		if f.count("GET", portalConfigs)+f.count("POST", portalConfigs) != 0 {
			t.Fatal("the portal's configurations were read or written")
		}
	})
}

func TestPortalSessionUsesTheAppsConfiguration(t *testing.T) {
	const sessions = "/v1/billing_portal/sessions"
	spec := load(t, "subscription-tool.json")
	open := func(t *testing.T, f *fake, c *stripe.Client) string {
		t.Helper()
		if _, err := c.Portal(context.Background(), "cus_1", "https://app.example.com/billing"); err != nil {
			t.Fatal(err)
		}
		return f.last("POST", sessions).Form["configuration"]
	}
	t.Run("the default until a sync, then its own, read once", func(t *testing.T) {
		f, srv := newFake(t)
		c := portalClient(t, spec, srv, stripe.Portal{})
		if got := open(t, f, c); got != "" {
			t.Fatalf("configuration = %q", got)
		}
		portalAction(t, c, false)
		if got := open(t, f, c); got != "bpc_1" {
			t.Fatalf("configuration = %q", got)
		}
		n := f.count("GET", portalConfigs)
		if open(t, f, c) != "bpc_1" || f.count("GET", portalConfigs) != n {
			t.Fatal("the configuration was read again")
		}
	})
	t.Run("deactivated while the client remembers it", func(t *testing.T) {
		f, srv := newFake(t)
		c := portalClient(t, spec, srv, stripe.Portal{})
		portalAction(t, c, false)
		if got := open(t, f, c); got != "bpc_1" {
			t.Fatalf("configuration = %q", got)
		}
		f.portals[0]["active"] = false
		if got := open(t, f, c); got != "" {
			t.Fatalf("configuration = %q, want the default", got)
		}
		portalAction(t, c, false)
		if got := open(t, f, c); got != "bpc_2" {
			t.Fatalf("configuration = %q, want the new one", got)
		}
		f.portals[1]["active"] = false
		portalAction(t, c, false)
		if got := open(t, f, c); got != "bpc_3" {
			t.Fatalf("configuration = %q, want the newest", got)
		}
	})
	t.Run("another failure is tried once", func(t *testing.T) {
		f, srv := newFake(t)
		c := portalClient(t, spec, srv, stripe.Portal{})
		portalAction(t, c, false)
		f.fail["POST "+sessions] = http.StatusBadRequest
		if _, err := c.Portal(context.Background(), "cus_1", "https://app.example.com/billing"); err == nil || f.count("POST", sessions) != 1 {
			t.Fatalf("err = %v after %d tries", err, f.count("POST", sessions))
		}
	})
	t.Run("the key may not list them", func(t *testing.T) {
		f, srv := newFake(t)
		f.fail["GET "+portalConfigs] = http.StatusForbidden
		if got := open(t, f, portalClient(t, spec, srv, stripe.Portal{})); got != "" {
			t.Fatalf("configuration = %q", got)
		}
	})
	t.Run("another failure is not hidden", func(t *testing.T) {
		f, srv := newFake(t)
		f.fail["GET "+portalConfigs] = http.StatusBadRequest
		if _, err := portalClient(t, spec, srv, stripe.Portal{}).Portal(context.Background(), "cus_1", "https://app.example.com/billing"); err == nil {
			t.Fatal("opened with the default configuration")
		}
	})
	t.Run("the dashboard's", func(t *testing.T) {
		f, srv := newFake(t)
		portalAction(t, portalClient(t, spec, srv, stripe.Portal{}), false)
		if got := open(t, f, portalClient(t, spec, srv, stripe.Portal{Dashboard: true})); got != "" {
			t.Fatalf("configuration = %q", got)
		}
	})
}

func TestCheck(t *testing.T) {
	const url = "https://auth.example.com/billing/webhook"
	spec := load(t, "subscription-tool.json")
	events := func() []any {
		var out []any
		for _, e := range stripe.WebhookEvents(spec) {
			out = append(out, e)
		}
		return out
	}
	endpoint := func(url, status string, events ...any) map[string]any {
		return map[string]any{"id": "we_1", "object": "webhook_endpoint", "url": url, "status": status, "enabled_events": events}
	}
	for _, tc := range []struct {
		name, url string
		change    func(*fake)
		item      string
		status    stripe.CheckStatus
		detail    string
		ok        bool
	}{
		{"all right", url, func(*fake) {}, "webhook endpoint", stripe.CheckOK, "", true},
		{"every event", url, func(f *fake) { f.endpoints = []map[string]any{endpoint(url, "enabled", "*")} }, "webhook endpoint", stripe.CheckOK, "", true},
		{"no endpoint", url, func(f *fake) { f.endpoints = nil }, "webhook endpoint", stripe.CheckWrong, "none is registered", false},
		{"another address", url, func(f *fake) { f.endpoints[0]["url"] = url + "/" }, "webhook endpoint", stripe.CheckWrong, "none is registered", false},
		{"disabled", url, func(f *fake) { f.endpoints[0]["status"] = "disabled" }, "webhook endpoint", stripe.CheckWrong, "disabled", false},
		{"disabled beside its replacement", url, func(f *fake) {
			f.endpoints = append([]map[string]any{endpoint(url, "disabled")}, f.endpoints...)
		}, "webhook endpoint", stripe.CheckOK, "", true},
		{"disabled after its replacement", url, func(f *fake) {
			f.endpoints = append(f.endpoints, endpoint(url, "disabled"))
		}, "webhook endpoint", stripe.CheckOK, "", true},
		{"without the schedules' events", url, func(f *fake) {
			f.endpoints = []map[string]any{endpoint(url, "enabled", "customer.subscription.updated")}
		}, "webhook endpoint", stripe.CheckWrong, "subscription_schedule.updated", false},
		{"may not read endpoints", url, func(f *fake) { f.fail["GET /v1/webhook_endpoints"] = 403 }, "webhook endpoint", stripe.CheckUnknown, "may not read", true},
		{"local", "http://auth.localhost:8087/billing/webhook", func(*fake) {}, "webhook endpoint", stripe.CheckUnknown, "stripe listen", true},
		{"no address", "", func(*fake) {}, "webhook endpoint", stripe.CheckUnknown, "", true},
		{"may not read schedules", url, func(f *fake) { f.fail["GET /v1/subscription_schedules"] = 403 }, "subscription schedules", stripe.CheckWrong, "may not read", false},
		{"may not read subscriptions", url, func(f *fake) { f.fail["GET /v1/subscriptions"] = 403 }, "subscriptions", stripe.CheckWrong, "may not read", false},
		{"may not read prices", url, func(f *fake) { f.fail["GET /v1/prices"] = 403 }, "catalog", stripe.CheckWrong, "may not read", false},
		{"may not read the portal", url, func(f *fake) { f.fail["GET "+portalConfigs] = 403 }, "catalog", stripe.CheckWrong, "may not read", false},
		{"a changed price", url, func(f *fake) { f.priceObjs["taskboard/plus/month"]["unit_amount"] = 1 }, "taskboard/plus/month", stripe.CheckWrong, "run a sync", false},
		{"an archived product", url, func(f *fake) { f.products["payforge_taskboard_plus"]["active"] = false }, "catalog", stripe.CheckWrong, "archived", false},
		{"two portals", url, func(f *fake) {
			f.portals = append(f.portals, map[string]any{"id": "bpc_2", "active": true, "metadata": map[string]any{"payforge_app": "taskboard"}})
		}, "catalog", stripe.CheckWrong, "more than one", false},
		{"no portal", url, func(f *fake) { f.portals = nil }, "taskboard portal", stripe.CheckWrong, "create_portal", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFake(t)
			c := newClient(t, spec, srv)
			if _, err := c.Sync(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			f.endpoints = []map[string]any{endpoint(url, "enabled", events()...)}
			tc.change(f)
			before := len(f.calls)
			r, err := c.Check(context.Background(), tc.url)
			if err != nil {
				t.Fatal(err)
			}
			if r.OK() != tc.ok || r.Mode != stripe.ModeTest {
				t.Errorf("ok = %v, mode %v: %+v", r.OK(), r.Mode, r.Items)
			}
			found := false
			for _, it := range r.Items {
				if it.Name == tc.item {
					found = true
					if it.Status != tc.status || !strings.Contains(it.Detail, tc.detail) {
						t.Errorf("item = %+v", it)
					}
				}
				if strings.Contains(it.Detail, secretKey) {
					t.Error("the key is in the report")
				}
			}
			if !found {
				t.Errorf("no %q in %+v", tc.item, r.Items)
			}
			for _, call := range f.calls[before:] {
				if call.Method != "GET" {
					t.Errorf("a check wrote: %s %s", call.Method, call.Path)
				}
			}
		})
	}
	t.Run("Stripe refuses the key", func(t *testing.T) {
		f, srv := newFake(t)
		f.fail["GET /v1/products/payforge_taskboard_plus"] = http.StatusUnauthorized
		if _, err := newClient(t, spec, srv).Check(context.Background(), url); err == nil {
			t.Fatal("no error")
		}
	})
}
