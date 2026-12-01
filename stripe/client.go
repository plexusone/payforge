package stripe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"

	stripesdk "github.com/stripe/stripe-go/v87"

	"github.com/plexusone/payforge"
	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

// Config configures a Client. It holds a secret: do not log it.
type Config struct {
	// SecretKey is the Stripe secret key. It is required.
	SecretKey string
	// HTTPClient sends the requests. The default is the library's client.
	HTTPClient *http.Client
	// APIURL replaces the Stripe API's base URL. It exists for tests that stand
	// in for Stripe; leave it empty otherwise.
	APIURL string
	// AllowedURLHosts are the hosts the success, cancel, refresh and return URLs
	// may name, so a URL taken from a request cannot send a buyer from Stripe to a
	// site of an attacker's choosing. Set it to your own hostnames. It is required
	// for checkout, the portal and onboarding links. A client that only syncs the
	// catalog may leave it empty. A URL must be https and may not carry a user
	// name or password.
	//
	// With a test-mode key, localhost and names under it (app.localhost) and
	// loopback addresses (127.0.0.0/8 and ::1) are also accepted, over http too, even when the list does
	// not name them, for local development.
	// With a live key they are never accepted: New refuses a list that names
	// one, and a URL on one is refused, since a live checkout that returns the
	// buyer to their own machine is always a misconfiguration.
	AllowedURLHosts []string
	// Locker, when set, is held per subject around a plan checkout, under the
	// same key the lifecycle uses, so two checkouts for one subject made at once
	// by different processes run in turn. See CheckoutPlan.
	Locker payforge.Locker
	// Seller is who sells to the buyer. The default is SellerStripe, Stripe
	// Managed Payments. Changing it affects new checkouts only: a subscription
	// stays with the seller it was bought from.
	Seller Seller
	// TaxCode is the Stripe tax code of everything the spec sells, such as
	// txcd_10103000 (software as a service, personal use). Sync sets it on each
	// product. Required with SellerStripe, where it must be one Stripe marks as
	// eligible for Managed Payments; optional with SellerSelf, where empty leaves
	// products' tax codes alone.
	TaxCode string
	// Portal is what the app's customer portal says. Sync keeps the portal.
	Portal Portal
	// MaxNetworkRetries is how often the library retries a request that failed
	// for a transient reason. The library's retries reuse the idempotency key.
	// Zero uses the library's default of 2.
	MaxNetworkRetries int64
}

// Client implements payforge.Billing for one spec on one Stripe account.
type Client struct {
	spec   *pricingspec.Spec
	sc     *stripesdk.Client
	hosts  map[string]bool
	mode   Mode
	locker payforge.Locker

	seller  Seller
	taxCode string

	portal   Portal
	portalMu sync.Mutex
	// portalID is the app's portal configuration, once found.
	portalID string
}

var _ payforge.Billing = (*Client)(nil)

// New returns a Client. It fails with payforge.ErrNotConfigured when there is no
// secret key, so a host that reaches this point without one is in free mode and
// should use payforge.Disabled, with the spec's errors when the spec is
// invalid, and with ErrUnknownSeller, ErrTaxCode or ErrSellerMarketplace when
// the seller cannot work.
func New(spec *pricingspec.Spec, cfg Config) (*Client, error) {
	if cfg.SecretKey == "" {
		return nil, payforge.ErrNotConfigured
	}
	if spec == nil {
		return nil, errors.New("stripe: no pricing spec")
	}
	for _, is := range spec.Validate() {
		return nil, fmt.Errorf("stripe: invalid pricing spec: %s", is.Message)
	}
	seller, err := checkSeller(spec, cfg)
	if err != nil {
		return nil, err
	}
	if err := checkPortal(cfg.Portal); err != nil {
		return nil, err
	}
	bc := &stripesdk.BackendConfig{
		HTTPClient: cfg.HTTPClient,
		// The library's default logger writes request details; a billing
		// library should not.
		LeveledLogger: &stripesdk.LeveledLogger{Level: stripesdk.LevelNull},
	}
	if cfg.APIURL != "" {
		bc.URL = stripesdk.String(strings.TrimRight(cfg.APIURL, "/"))
	}
	if cfg.MaxNetworkRetries > 0 {
		bc.MaxNetworkRetries = stripesdk.Int64(cfg.MaxNetworkRetries)
	}
	hosts := map[string]bool{}
	for _, h := range cfg.AllowedURLHosts {
		h = canonicalHost(strings.TrimSpace(h))
		if h == "" || strings.ContainsAny(h, "/:@*") {
			return nil, fmt.Errorf("stripe: AllowedURLHosts entry %q is not a hostname", h)
		}
		hosts[h] = true
	}
	mode := KeyMode(cfg.SecretKey)
	if mode == ModeLive {
		for h := range hosts {
			if isLoopback(h) {
				return nil, fmt.Errorf("stripe: AllowedURLHosts names %q, which a live key never redirects to", h)
			}
		}
	}
	return &Client{spec: spec, hosts: hosts, mode: mode, locker: cfg.Locker, seller: seller, taxCode: cfg.TaxCode, portal: cfg.Portal, sc: stripesdk.NewClient(cfg.SecretKey, stripesdk.WithBackends(stripesdk.NewBackendsWithConfig(bc)))}, nil
}

// Mode is the mode of the client's key. Give it to the Webhook, so events of the
// other mode are not acted on.
func (c *Client) Mode() Mode { return c.mode }

// Enabled reports true: a Client has a key.
func (*Client) Enabled() bool { return true }

// Plan resolves a stored plan; an unknown plan is the spec's default plan.
func (c *Client) Plan(stored string) pricingspec.Plan { return c.spec.PlanOrDefault(stored) }

// subjectPattern limits what may be used as an ID: the ID is placed in a search
// query and in idempotency keys.
var subjectPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func checkSubject(s payforge.Subject) error {
	if !subjectPattern.MatchString(s.ID) {
		return fmt.Errorf("%w: ID must be 1 to 128 letters, digits and . _ : -", payforge.ErrInvalidSubject)
	}
	return nil
}

// checkURL requires an absolute https address with no user name or password on
// a host in AllowedURLHosts. With a test-mode key a loopback host also passes,
// over http too, for local development; with a live key it never does. With no
// hosts allowed nothing else passes, so a host that forgot to set them cannot be
// used as an open redirect.
func (c *Client) checkURL(raw string) error {
	bad := func() error { return fmt.Errorf("%w: %q", payforge.ErrInvalidURL, raw) }
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return bad()
	}
	host := canonicalHost(u.Hostname())
	local := isLoopback(host)
	if local && c.mode != ModeTest {
		return fmt.Errorf("%w: host %q is loopback, which a live key never redirects to", payforge.ErrInvalidURL, host)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !local {
			return bad()
		}
	default:
		return bad()
	}
	switch {
	case local, c.hosts[host]:
		return nil
	case len(c.hosts) == 0:
		return fmt.Errorf("%w: host %q is not allowed: set Config.AllowedURLHosts", payforge.ErrInvalidURL, host)
	default:
		return fmt.Errorf("%w: host %q is not allowed", payforge.ErrInvalidURL, host)
	}
}

// canonicalHost lowercases host and drops a trailing root dot, so app.localhost.
// and app.localhost are the same host.
func canonicalHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// isLoopback reports whether host, as canonicalHost returns it, is localhost, a
// name under it, which RFC 6761 reserves for the loopback interface, or a
// loopback address (127.0.0.0/8 or ::1).
func isLoopback(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.IsLoopback()
}

// withSessionID appends the placeholder Stripe replaces with the checkout
// session's ID, unless the URL already has it. It goes before any fragment, which
// a server never sees.
func withSessionID(u string) string {
	if strings.Contains(u, "{CHECKOUT_SESSION_ID}") {
		return u
	}
	frag := ""
	if i := strings.Index(u, "#"); i >= 0 {
		u, frag = u[:i], u[i:]
	}
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	return u + sep + "session_id={CHECKOUT_SESSION_ID}" + frag
}

// priceID finds the active price for a lookup key.
func (c *Client) priceID(ctx context.Context, lookupKey string) (string, error) {
	list := c.sc.V1Prices.List(ctx, &stripesdk.PriceListParams{
		Active:     stripesdk.Bool(true),
		LookupKeys: []*string{stripesdk.String(lookupKey)},
		ListParams: stripesdk.ListParams{Limit: stripesdk.Int64(1)},
	})
	for p, err := range list.All(ctx) {
		if err != nil {
			return "", fmt.Errorf("stripe: look up price %q: %w", lookupKey, err)
		}
		return p.ID, nil
	}
	return "", fmt.Errorf("%w: %s", payforge.ErrNotSynced, lookupKey)
}
