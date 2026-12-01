package stripe

import (
	"errors"
	"fmt"
	"regexp"

	stripesdk "github.com/stripe/stripe-go/v87"

	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

// Seller is who sells to the buyer, the merchant of record.
type Seller string

const (
	// SellerStripe sells through Stripe Managed Payments, and is the default:
	// Stripe, as Link, is the merchant of record. It collects and remits sales
	// tax, VAT and GST, screens for fraud, answers disputes and supports the
	// buyer's payment, for a fee on each transaction on top of processing. It
	// may refund a buyer. It sells digital products only, needs Config.TaxCode,
	// and does not support Connect, so a spec with a marketplace cannot use it.
	SellerStripe Seller = "stripe"
	// SellerSelf sells in the account's own name. The account's owner is the
	// merchant of record and is responsible for tax, fraud and disputes.
	SellerSelf Seller = "self"
)

// Errors New returns for a seller that cannot work.
var (
	// ErrUnknownSeller means Config.Seller is neither SellerStripe nor
	// SellerSelf.
	ErrUnknownSeller = errors.New("stripe: unknown seller")
	// ErrTaxCode means Config.TaxCode is missing, which SellerStripe needs, or
	// is not a tax code.
	ErrTaxCode = errors.New("stripe: tax code")
	// ErrSellerMarketplace means the spec has a marketplace or a product whose
	// price a seller sets. Sellers are paid through Connect, which SellerStripe
	// does not support.
	ErrSellerMarketplace = errors.New("stripe: SellerStripe does not support a marketplace")
)

var taxCodePattern = regexp.MustCompile(`^txcd_[0-9]{8}$`)

// ParseSeller reads a seller from configuration; empty is SellerStripe.
func ParseSeller(s string) (Seller, error) {
	switch Seller(s) {
	case "", SellerStripe:
		return SellerStripe, nil
	case SellerSelf:
		return SellerSelf, nil
	}
	return "", fmt.Errorf("%w: %q", ErrUnknownSeller, s)
}

// checkSeller resolves the configuration's seller and checks what it needs.
func checkSeller(spec *pricingspec.Spec, cfg Config) (Seller, error) {
	seller, err := ParseSeller(string(cfg.Seller))
	if err != nil {
		return "", err
	}
	if cfg.TaxCode != "" && !taxCodePattern.MatchString(cfg.TaxCode) {
		return "", fmt.Errorf("%w: %q is not a tax code, such as txcd_10103000", ErrTaxCode, cfg.TaxCode)
	}
	if seller == SellerStripe {
		if spec.Marketplace != nil || hasSellerSet(spec) {
			return "", fmt.Errorf("%w: set Config.Seller to SellerSelf", ErrSellerMarketplace)
		}
		if cfg.TaxCode == "" {
			return "", fmt.Errorf("%w: SellerStripe needs Config.TaxCode", ErrTaxCode)
		}
	}
	return seller, nil
}

func hasSellerSet(spec *pricingspec.Spec) bool {
	for _, p := range spec.Products {
		if p.SellerSet {
			return true
		}
	}
	return false
}

// Seller is who sells to the buyer.
func (c *Client) Seller() Seller { return c.seller }

// managedPayments are a checkout session's Managed Payments settings. They are
// always stated: an account's dashboard can make Managed Payments the default,
// and SellerSelf must not become it, with its fee, by saying nothing.
func (c *Client) managedPayments() *stripesdk.CheckoutSessionCreateManagedPaymentsParams {
	return &stripesdk.CheckoutSessionCreateManagedPaymentsParams{Enabled: stripesdk.Bool(c.seller == SellerStripe)}
}

// sellerKeyParts are the parts of an idempotency key that the seller adds, so
// changing it does not repeat a request with other parameters.
func (c *Client) sellerKeyParts() []string {
	return []string{"seller", string(c.seller), c.taxCode}
}
