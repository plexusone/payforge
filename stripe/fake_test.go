package stripe_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/plexusone/payforge/stripe"
	"github.com/plexusone/systemspec-pricingpackaging/pricingspec"
)

// secretKey is an obviously fake key; tests check it never appears in errors.
const secretKey = "sk_test_do_not_leak_this_value" //nolint:gosec // G101: a fake key for a test

// testHosts are the hosts the tests' return URLs name.
var testHosts = []string{"app.example.com"}

// call is one request the fake received.
type call struct {
	Method, Path  string
	Form          map[string]string
	Auth, IdemKey string
}

// fake stands in for the Stripe API.
type fake struct {
	t  *testing.T
	mu sync.Mutex

	calls []call
	// prices maps a lookup key to a price ID; a missing key lists nothing.
	prices map[string]string
	// customers is the result of a customer search.
	customers []string
	// subscriptions is the status of each subscription the customer has.
	subscriptions []string
	// subscriptionObjs, when set, are returned whole instead of subscriptions.
	subscriptionObjs []map[string]any
	// products and priceObjs hold what a sync reads and writes, by product ID
	// and by lookup key. A GET of a price whose key is in priceObjs returns it;
	// otherwise prices holds just an ID.
	products  map[string]map[string]any
	priceObjs map[string]map[string]any
	nextPrice int
	// accounts holds connected accounts by ID; a missing one answers 404.
	accounts map[string]map[string]any
	// idem holds the responses stored under idempotency keys.
	idemMu sync.Mutex
	idem   map[string]stored
	// deadNext makes the next checkout session look completed: it has no URL, as
	// Stripe's replay of a finished session does.
	deadNext bool
	// openSessions are the customer's open checkout sessions, listed by GET and
	// removed when expired.
	openSessions []map[string]any
	// schedules holds subscription schedules by ID; a missing one answers 404.
	schedules map[string]map[string]any
	// portals are the account's portal configurations, and endpoints its webhook
	// endpoints.
	portals   []map[string]any
	endpoints []map[string]any
	// fail makes the named "METHOD path" answer with a Stripe error.
	fail map[string]int
}

func newFake(t *testing.T) (*fake, *httptest.Server) {
	t.Helper()
	f := &fake{t: t, prices: map[string]string{}, fail: map[string]int{},
		products: map[string]map[string]any{}, priceObjs: map[string]map[string]any{},
		accounts: map[string]map[string]any{}, schedules: map[string]map[string]any{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

// stored is a response Stripe would replay for an idempotency key.
type stored struct {
	form   string
	status int
	body   []byte
}

// ServeHTTP enforces idempotency as Stripe does: a key reused with the same
// parameters replays the first response, and with different parameters is an
// idempotency_error. The library gives every POST a random key of its own, so
// only the keys payforge sets collide.
func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if r.Method != "POST" || key == "" {
		f.serve(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		f.t.Errorf("parse form: %v", err)
	}
	fp := r.PostForm.Encode()
	f.idemMu.Lock()
	defer f.idemMu.Unlock()
	if old, ok := f.idem[key]; ok {
		w.Header().Set("Content-Type", "application/json")
		if old.form != fp {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"idempotency_error","message":"Keys for idempotent requests can only be used with the same parameters they were first used with."}}`))
			return
		}
		w.WriteHeader(old.status)
		_, _ = w.Write(old.body)
		return
	}
	rec := httptest.NewRecorder()
	f.serve(rec, r)
	if f.idem == nil {
		f.idem = map[string]stored{}
	}
	f.idem[key] = stored{form: fp, status: rec.Code, body: rec.Body.Bytes()}
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		f.t.Errorf("parse form: %v", err)
	}
	form := map[string]string{}
	for k, v := range r.Form {
		form[k] = v[0]
	}
	f.mu.Lock()
	f.calls = append(f.calls, call{r.Method, r.URL.Path, form, r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key")})
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if status, ok := f.fail[r.Method+" "+r.URL.Path]; ok {
		code := "parameter_invalid_empty"
		if status == http.StatusNotFound {
			code = "resource_missing"
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"` + code + `","message":"Something is wrong"}}`))
		return
	}
	list := func(url string, data []map[string]any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "url": url, "has_more": false, "data": data})
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/v1/products/") {
		id := strings.TrimPrefix(r.URL.Path, "/v1/products/")
		prod, ok := f.products[id]
		switch {
		case r.Method == "GET" && !ok:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such product"}}`))
		case r.Method == "GET":
			_ = json.NewEncoder(w).Encode(prod)
		case r.Method == "POST" && ok: // update
			if v, has := form["name"]; has {
				prod["name"] = v
			}
			if v, has := form["tax_code"]; has {
				prod["tax_code"] = v
			}
			meta, _ := prod["metadata"].(map[string]any)
			for k, v := range form {
				if strings.HasPrefix(k, "metadata[") {
					meta[strings.TrimSuffix(strings.TrimPrefix(k, "metadata["), "]")] = v
				}
			}
			_ = json.NewEncoder(w).Encode(prod)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	if id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/"), "/expire"); ok && r.Method == "POST" {
		kept := f.openSessions[:0]
		for _, s := range f.openSessions {
			if s["id"] != id {
				kept = append(kept, s)
			}
		}
		f.openSessions = kept
		if err := json.NewEncoder(w).Encode(map[string]any{"id": id, "object": "checkout.session", "status": "expired"}); err != nil {
			f.t.Errorf("write expired session: %v", err)
		}
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/v1/subscription_schedules/"); ok && r.Method == "GET" {
		sched, ok := f.schedules[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such schedule"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(sched)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/v1/billing_portal/configurations/"); ok && r.Method == "POST" {
		for _, p := range f.portals {
			if p["id"] == id {
				f.setPortal(p, r.PostForm)
				_ = json.NewEncoder(w).Encode(f.shownPortal(p, false))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/accounts/") && r.Method == "GET" {
		acct, ok := f.accounts[strings.TrimPrefix(r.URL.Path, "/v1/accounts/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such account"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(acct)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /v1/accounts":
		_, _ = w.Write([]byte(`{"id":"acct_new123","object":"account","type":"express"}`))
	case "POST /v1/account_links":
		_, _ = w.Write([]byte(`{"object":"account_link","url":"https://connect.example/onboard/1","expires_at":1}`))
	case "POST /v1/products":
		meta := map[string]any{}
		for k, v := range form {
			if strings.HasPrefix(k, "metadata[") {
				meta[strings.TrimSuffix(strings.TrimPrefix(k, "metadata["), "]")] = v
			}
		}
		f.products[form["id"]] = map[string]any{"id": form["id"], "object": "product", "name": form["name"], "active": true, "metadata": meta}
		if v, has := form["tax_code"]; has {
			f.products[form["id"]]["tax_code"] = v
		}
		_ = json.NewEncoder(w).Encode(f.products[form["id"]])
	case "POST /v1/prices":
		f.nextPrice++
		meta := map[string]any{}
		for k, v := range form {
			if strings.HasPrefix(k, "metadata[") {
				meta[strings.TrimSuffix(strings.TrimPrefix(k, "metadata["), "]")] = v
			}
		}
		amount, _ := strconv.ParseInt(form["unit_amount"], 10, 64)
		obj := map[string]any{"id": fmt.Sprintf("price_new_%d", f.nextPrice), "object": "price", "active": true,
			"unit_amount": amount, "currency": form["currency"], "product": form["product"],
			"lookup_key": form["lookup_key"], "metadata": meta}
		if iv, ok := form["recurring[interval]"]; ok {
			obj["recurring"] = map[string]any{"interval": iv, "interval_count": 1}
		}
		f.priceObjs[form["lookup_key"]] = obj
		_ = json.NewEncoder(w).Encode(obj)
	case "GET /v1/prices":
		var data []map[string]any
		if obj, ok := f.priceObjs[form["lookup_keys[0]"]]; ok {
			data = append(data, obj)
		} else if id, ok := f.prices[form["lookup_keys[0]"]]; ok {
			data = append(data, map[string]any{"id": id, "object": "price", "lookup_key": form["lookup_keys[0]"]})
		}
		list("/v1/prices", data)
	case "GET /v1/customers/search":
		var data []map[string]any
		for _, id := range f.customers {
			data = append(data, map[string]any{"id": id, "object": "customer"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "search_result", "url": "/v1/customers/search", "has_more": false, "data": data})
	case "POST /v1/customers":
		_, _ = w.Write([]byte(`{"id":"cus_new","object":"customer"}`))
	case "GET /v1/subscriptions":
		data := f.subscriptionObjs
		for _, s := range f.subscriptions {
			data = append(data, map[string]any{"id": "sub_1", "object": "subscription", "status": s})
		}
		list("/v1/subscriptions", data)
	case "POST /v1/checkout/sessions":
		if f.deadNext {
			f.deadNext = false
			_, _ = w.Write([]byte(`{"id":"cs_test_dead","object":"checkout.session","status":"complete","url":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"cs_test_1","object":"checkout.session","url":"https://checkout.example/cs_test_1"}`))
	case "GET /v1/checkout/sessions":
		list("/v1/checkout/sessions", f.openSessions)
	case "GET /v1/subscription_schedules":
		list("/v1/subscription_schedules", nil)
	case "GET /v1/webhook_endpoints":
		list("/v1/webhook_endpoints", f.endpoints)
	case "GET /v1/billing_portal/configurations":
		data := make([]map[string]any, 0, len(f.portals))
		for _, p := range f.portals {
			if a := form["active"]; a == "" || (a == "true") == (p["active"] == true) {
				data = append(data, f.shownPortal(p, form["expand[0]"] == "data.features.subscription_update.products"))
			}
		}
		list("/v1/billing_portal/configurations", data)
	case "POST /v1/billing_portal/configurations":
		p := map[string]any{"id": fmt.Sprintf("bpc_%d", len(f.portals)+1), "object": "billing_portal.configuration", "active": true}
		f.setPortal(p, r.PostForm)
		f.defaultQuantities(p)
		f.portals = append(f.portals, p)
		_ = json.NewEncoder(w).Encode(f.shownPortal(p, false))
	case "POST /v1/billing_portal/sessions":
		for _, p := range f.portals {
			if p["id"] == form["configuration"] && p["active"] != true {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"The configuration is not active"}}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"id":"bps_1","object":"billing_portal.session","url":"https://portal.example/bps_1"}`))
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// last returns the most recent call to a path, or fails the test.
func (f *fake) last(method, path string) call {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].Method == method && f.calls[i].Path == path {
			return f.calls[i]
		}
	}
	f.t.Fatalf("no %s %s call; got %+v", method, path, f.calls)
	return call{}
}

func (f *fake) count(method, path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Method == method && c.Path == path {
			n++
		}
	}
	return n
}

func load(t *testing.T, name string) *pricingspec.Spec {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	s, err := pricingspec.Parse(data)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

func newClient(t *testing.T, spec *pricingspec.Spec, srv *httptest.Server) *stripe.Client {
	t.Helper()
	c, err := stripe.New(spec, stripe.Config{SecretKey: secretKey, APIURL: srv.URL, AllowedURLHosts: testHosts, Seller: stripe.SellerSelf})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// setPortal applies a form's nested keys, such as features[invoice_history][enabled],
// to a portal configuration. A list is replaced whole, and an empty value unsets.
func (f *fake) setPortal(p map[string]any, form map[string][]string) {
	reset := map[string]bool{}
	for k, vs := range form {
		if strings.HasPrefix(k, "expand") {
			continue
		}
		path := strings.Split(strings.ReplaceAll(k, "]", ""), "[")
		// A list's first mention in a request drops what it held.
		for i, seg := range path {
			if _, err := strconv.Atoi(seg); err != nil {
				continue
			}
			if at := strings.Join(path[:i], "."); !reset[at] {
				reset[at] = true
				node := p
				for _, s := range path[:i] {
					next, ok := node[s].(map[string]any)
					if !ok {
						next = map[string]any{}
						node[s] = next
					}
					node = next
				}
				for s := range node {
					delete(node, s)
				}
			}
			break
		}
		node := p
		for _, s := range path[:len(path)-1] {
			next, ok := node[s].(map[string]any)
			if !ok {
				next = map[string]any{}
				node[s] = next
			}
			node = next
		}
		last := path[len(path)-1]
		switch vs[0] {
		case "true", "false":
			node[last] = vs[0] == "true"
		case "":
			node[last] = nil
		default:
			node[last] = vs[0]
		}
	}
}

// shownPortal is a configuration as a list shows it: numbered keys are lists, and
// the products are there only when expanded.
func (f *fake) shownPortal(p map[string]any, products bool) map[string]any {
	var show func(v any) any
	show = func(v any) any {
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		if _, isList := m["0"]; isList {
			out := make([]any, len(m))
			for k, e := range m {
				i, err := strconv.Atoi(k)
				if err != nil || i >= len(out) {
					f.t.Errorf("portal list key %q", k)
					continue
				}
				out[i] = show(e)
			}
			return out
		}
		out := map[string]any{}
		for k, e := range m {
			out[k] = show(e)
		}
		return out
	}
	out, _ := show(p).(map[string]any)
	if feats, ok := out["features"].(map[string]any); ok && !products {
		if upd, ok := feats["subscription_update"].(map[string]any); ok {
			delete(upd, "products")
		}
	}
	return out
}

// defaultQuantities lets buyers change the quantity of a product whose creation
// did not say, so a sync that leaves it out does not read back as it was made.
func (f *fake) defaultQuantities(p map[string]any) {
	feats, _ := p["features"].(map[string]any)
	upd, _ := feats["subscription_update"].(map[string]any)
	products, _ := upd["products"].(map[string]any)
	for _, v := range products {
		if prod, ok := v.(map[string]any); ok && prod["adjustable_quantity"] == nil {
			prod["adjustable_quantity"] = map[string]any{"enabled": true}
		}
	}
}
