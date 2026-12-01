package stripe_test

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/plexusone/payforge"
	"github.com/plexusone/payforge/stripe"
	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

const saas = "txcd_10103000"

func sellerClient(t *testing.T, spec *pricingspec.Spec, srv *httptest.Server, seller stripe.Seller, taxCode string) *stripe.Client {
	t.Helper()
	c, err := stripe.New(spec, stripe.Config{SecretKey: secretKey, APIURL: srv.URL, AllowedURLHosts: testHosts, Seller: seller, TaxCode: taxCode})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSellerConfiguration(t *testing.T) {
	sub, market := load(t, "subscription-tool.json"), load(t, "marketplace.json")
	for _, tt := range []struct {
		name    string
		spec    *pricingspec.Spec
		seller  stripe.Seller
		taxCode string
		want    error
		is      stripe.Seller
	}{
		{"the default is Stripe", sub, "", saas, nil, stripe.SellerStripe},
		{"Stripe", sub, stripe.SellerStripe, saas, nil, stripe.SellerStripe},
		{"the default without a tax code", sub, "", "", stripe.ErrTaxCode, ""},
		{"a malformed tax code", sub, "", "saas", stripe.ErrTaxCode, ""},
		{"self without a tax code", sub, stripe.SellerSelf, "", nil, stripe.SellerSelf},
		{"self with a tax code", sub, stripe.SellerSelf, saas, nil, stripe.SellerSelf},
		{"self with a malformed tax code", sub, stripe.SellerSelf, "txcd_1", stripe.ErrTaxCode, ""},
		{"unknown", sub, "link", saas, stripe.ErrUnknownSeller, ""},
		{"Stripe with a marketplace", market, "", saas, stripe.ErrSellerMarketplace, ""},
		{"self with a marketplace", market, stripe.SellerSelf, "", nil, stripe.SellerSelf},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, err := stripe.New(tt.spec, stripe.Config{SecretKey: secretKey, Seller: tt.seller, TaxCode: tt.taxCode})
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if err != nil {
				if strings.Contains(err.Error(), secretKey) {
					t.Error("the error holds the key")
				}
				return
			}
			if c.Seller() != tt.is {
				t.Errorf("seller = %q, want %q", c.Seller(), tt.is)
			}
		})
	}
}

func TestSellerSetProductNeedsSelf(t *testing.T) {
	spec := load(t, "marketplace.json")
	spec.Marketplace = nil
	if len(spec.Validate()) > 0 {
		t.Skip("the spec is not valid without its marketplace")
	}
	if _, err := stripe.New(spec, stripe.Config{SecretKey: secretKey, TaxCode: saas}); !errors.Is(err, stripe.ErrSellerMarketplace) {
		t.Errorf("err = %v, want ErrSellerMarketplace", err)
	}
}

func TestPlanCheckoutStatesTheSeller(t *testing.T) {
	for seller, want := range map[stripe.Seller]string{stripe.SellerStripe: "true", stripe.SellerSelf: "false"} {
		f, srv := newFake(t)
		spec := load(t, "subscription-tool.json")
		f.prices[payforge.PlanLookupKey(spec.App, "plus", pricingspec.IntervalMonth)] = "price_1"
		c := sellerClient(t, spec, srv, seller, saas)
		if _, err := c.CheckoutPlan(t.Context(), payforge.PlanCheckout{Subject: payforge.Subject{ID: "org-1"}, Plan: "plus",
			Interval: pricingspec.IntervalMonth, SuccessURL: "https://app.example.com/ok", CancelURL: "https://app.example.com/no"}); err != nil {
			t.Fatal(err)
		}
		form := f.last("POST", "/v1/checkout/sessions").Form
		if got := form["managed_payments[enabled]"]; got != want {
			t.Errorf("%s: managed_payments[enabled] = %q, want %q", seller, got, want)
		}
		// Stripe refuses a managed session that has any of these.
		for k := range form {
			for _, refused := range []string{"automatic_tax", "tax_id_collection", "payment_method_types", "payment_method_configuration",
				"customer_update", "adaptive_pricing", "shipping_", "invoice_creation", "subscription_data[default_tax_rates]",
				"subscription_data[application_fee_percent]", "subscription_data[on_behalf_of]", "subscription_data[transfer_data]",
				"subscription_data[invoice_settings]"} {
				if strings.HasPrefix(k, refused) {
					t.Errorf("%s: the session has %s, which Managed Payments refuses", seller, k)
				}
			}
		}
	}
}

// A buyer who starts a checkout before and after the seller changes gets a
// session for each, not the first one again.
func TestTheSellerIsPartOfTheIdempotencyKey(t *testing.T) {
	f, srv := newFake(t)
	spec := load(t, "subscription-tool.json")
	f.prices[payforge.PlanLookupKey(spec.App, "plus", pricingspec.IntervalMonth)] = "price_1"
	keys := map[string]bool{}
	for _, c := range []*stripe.Client{
		sellerClient(t, spec, srv, stripe.SellerStripe, saas),
		sellerClient(t, spec, srv, stripe.SellerSelf, saas),
		sellerClient(t, spec, srv, stripe.SellerStripe, "txcd_10103001"),
	} {
		if _, err := c.CheckoutPlan(t.Context(), payforge.PlanCheckout{Subject: payforge.Subject{ID: "org-1"}, Plan: "plus",
			Interval: pricingspec.IntervalMonth, SuccessURL: "https://app.example.com/ok", CancelURL: "https://app.example.com/no"}); err != nil {
			t.Fatal(err)
		}
		keys[f.last("POST", "/v1/checkout/sessions").IdemKey] = true
	}
	if len(keys) != 3 {
		t.Errorf("%d different keys, want 3", len(keys))
	}
}

func TestSyncSetsTheTaxCode(t *testing.T) {
	f, srv := newFake(t)
	spec := load(t, "subscription-tool.json")
	sync := func(seller stripe.Seller, code string, dryRun bool) stripe.SyncReport {
		t.Helper()
		r, err := sellerClient(t, spec, srv, seller, code).Sync(t.Context(), dryRun)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	all := func(want string) {
		t.Helper()
		if len(f.products) == 0 {
			t.Fatal("no products")
		}
		for id, p := range f.products {
			if got, _ := p["tax_code"].(string); got != want {
				t.Errorf("%s: tax code %q, want %q", id, got, want)
			}
		}
	}
	sync(stripe.SellerSelf, "", false)
	all("")
	if r := sync(stripe.SellerStripe, saas, true); !r.Changed() {
		t.Error("the dry run reports no change")
	}
	all("")
	sync(stripe.SellerStripe, saas, false)
	all(saas)
	if r := sync(stripe.SellerStripe, saas, false); r.Changed() {
		t.Errorf("a second sync changed %+v", r.Actions)
	}
	sync(stripe.SellerStripe, "txcd_10103001", false)
	all("txcd_10103001")
	// Without a tax code SellerSelf leaves them alone.
	if r := sync(stripe.SellerSelf, "", false); r.Changed() {
		t.Errorf("without a tax code sync changed %+v", r.Actions)
	}
	all("txcd_10103001")
}

func TestSyncCreatesProductsWithTheTaxCode(t *testing.T) {
	f, srv := newFake(t)
	if _, err := sellerClient(t, load(t, "subscription-tool.json"), srv, "", saas).Sync(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	for id, p := range f.products {
		if p["tax_code"] != saas {
			t.Errorf("%s: %v", id, p["tax_code"])
		}
	}
}

// Connect accounts cannot have Managed Payments, so a marketplace sale does
// not mention it.
func TestSaleCheckoutDoesNotMentionManagedPayments(t *testing.T) {
	f, srv := newFake(t)
	f.ready(true)
	if _, err := sellerClient(t, load(t, "marketplace.json"), srv, stripe.SellerSelf, saas).CheckoutSale(t.Context(), saleIn("listing", 2599)); err != nil {
		t.Fatal(err)
	}
	for k := range f.last("POST", "/v1/checkout/sessions").Form {
		if strings.HasPrefix(k, "managed_payments") {
			t.Errorf("the sale has %s", k)
		}
	}
}
