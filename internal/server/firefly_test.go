package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// ffTx is what Firefly III receives when a transaction is created.
type ffTx struct {
	Type          string   `json:"type"`
	Date          string   `json:"date"`
	Amount        string   `json:"amount"`
	Description   string   `json:"description"`
	SourceName    string   `json:"source_name"`
	DestinationID string   `json:"destination_id"`
	Notes         string   `json:"notes"`
	CategoryID    int64    `json:"category_id"`
	Tags          []string `json:"tags"`
	ExternalID    string   `json:"external_id"`
}

// fakeFF is what the fake Firefly III saw: what was booked, updated and
// deleted, and which transaction ids it still has.
type fakeFF struct {
	mu      sync.Mutex
	booked  []ffTx
	updated []ffTx
	deleted []string
	live    map[string]bool
	nextID  int
}

func (f *fakeFF) Booked() []ffTx {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ffTx(nil), f.booked...)
}

func (f *fakeFF) Updated() []ffTx {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ffTx(nil), f.updated...)
}

func (f *fakeFF) Deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

// Forget says a transaction is gone from Firefly, the way deleting it in
// the Firefly III interface would.
func (f *fakeFF) Forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, id)
}

// fakeFirefly is a Firefly III stand-in: it serves /api/v1/accounts and
// takes /api/v1/transactions - booked, updated and deleted - only for the
// bearer token it was started with. Booked transactions answer with the
// ids 42, 43, ... and anything else answers 404.
func fakeFirefly(t *testing.T, token string) (*httptest.Server, *fakeFF) {
	t.Helper()
	f := &fakeFF{live: map[string]bool{}, nextID: 41}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/accounts":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"7","attributes":{"name":"Rent account","currency_code":"EUR","type":"asset-account"}},` +
				`{"id":"8","attributes":{"name":"Savings","currency_code":"EUR","type":"asset-account"}}]}`))
		case r.URL.Path == "/api/v1/categories":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"3","attributes":{"name":"Rent"}},` +
				`{"id":"4","attributes":{"name":"Home"}}]}`))
		case r.URL.Path == "/api/v1/tags":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"5","attributes":{"tag":"rental"}},` +
				`{"id":"6","attributes":{"tag":"income"}}]}`))
		case r.URL.Path == "/api/v1/transactions" && r.Method == http.MethodPost:
			// Firefly wants the transactions wrapped in an array.
			var wrap struct {
				Transactions []ffTx `json:"transactions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&wrap)
			for _, tx := range wrap.Transactions {
				if tx.DestinationID == "bad" {
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = w.Write([]byte(`{"message":"The given data was invalid.","errors":{"transactions.0.destination_id":["The selected destination id is invalid."]}}`))
					return
				}
			}
			f.mu.Lock()
			f.nextID++
			txID := strconv.Itoa(f.nextID)
			f.live[txID] = true
			f.booked = append(f.booked, wrap.Transactions...)
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"data":{"id":"` + txID + `","attributes":{}}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/transactions/") && (r.Method == http.MethodPut || r.Method == http.MethodDelete):
			txID := strings.TrimPrefix(r.URL.Path, "/api/v1/transactions/")
			f.mu.Lock()
			alive := f.live[txID]
			if alive {
				if r.Method == http.MethodPut {
					var wrap struct {
						Transactions []ffTx `json:"transactions"`
					}
					_ = json.NewDecoder(r.Body).Decode(&wrap)
					f.updated = append(f.updated, wrap.Transactions...)
				} else {
					delete(f.live, txID)
					f.deleted = append(f.deleted, txID)
				}
			}
			f.mu.Unlock()
			if !alive {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Not found"}`))
				return
			}
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"id":"` + txID + `","attributes":{}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, f
}

func TestFireflyConnection(t *testing.T) {
	a := newApp(t, nil)
	ff, _ := fakeFirefly(t, "secret-token")

	// nothing saved yet: the test says what to do
	m := a.ok(a.alice, "POST", "/api/v1/integrations/test", map[string]any{"which": "firefly"})
	if m["ok"] != false {
		t.Fatalf("expected not ok without settings, got %v", m)
	}

	// save the connection
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_url": ff.URL + "/", "firefly_token": "secret-token"})
	st := a.ok(a.alice, "GET", "/api/v1/settings", nil)
	if st["firefly_configured"] != true {
		t.Fatalf("expected firefly_configured, got %v", st["firefly_configured"])
	}
	if st["firefly_url"] != ff.URL {
		t.Fatalf("expected the trailing slash trimmed, got %v", st["firefly_url"])
	}
	// the optional public URL is kept as it is: the app's Firefly links use
	// it when the instance URL is an internal address
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_public_url": "https://firefly.example.net"})
	st = a.ok(a.alice, "GET", "/api/v1/settings", nil)
	if st["firefly_public_url"] != "https://firefly.example.net" {
		t.Fatalf("the public URL should be kept, got %v", st["firefly_public_url"])
	}
	if tok, _ := st["firefly_token"].(string); tok == "secret-token" {
		t.Fatal("the token must come back masked")
	}

	// the test endpoint reaches the instance with the saved token
	m = a.ok(a.alice, "POST", "/api/v1/integrations/test", map[string]any{"which": "firefly"})
	if m["ok"] != true {
		t.Fatalf("expected ok, got %v", m)
	}

	// a masked token sent back does not overwrite the saved one
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_token": st["firefly_token"]})
	m = a.ok(a.alice, "POST", "/api/v1/integrations/test", map[string]any{"which": "firefly"})
	if m["ok"] != true {
		t.Fatalf("expected the saved token to survive, got %v", m)
	}

	// a wrong token typed into the form fails
	m = a.ok(a.alice, "POST", "/api/v1/integrations/test", map[string]any{"which": "firefly", "key": "wrong"})
	if m["ok"] != false {
		t.Fatalf("expected a wrong token to fail, got %v", m)
	}

	// disconnect clears both
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_url": "", "firefly_token": ""})
	st = a.ok(a.alice, "GET", "/api/v1/settings", nil)
	if st["firefly_configured"] != false {
		t.Fatalf("expected firefly_configured off after disconnect, got %v", st)
	}
}

func TestFireflyAccounts(t *testing.T) {
	a := newApp(t, nil)

	// not set up: say what to do
	a.expect(400, a.alice, "GET", "/api/v1/firefly/accounts", nil)

	ff, _ := fakeFirefly(t, "secret-token")
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_url": ff.URL, "firefly_token": "secret-token"})
	accts := a.list(a.alice, "/api/v1/firefly/accounts")
	if len(accts) != 2 {
		t.Fatalf("%d accounts, want 2", len(accts))
	}
	first := accts[0].(map[string]any)
	if first["name"] != "Rent account" || first["currency"] != "EUR" || first["id"] != "7" {
		t.Fatalf("account not parsed: %v", first)
	}
}

func TestFireflyPaymentBooking(t *testing.T) {
	a := newApp(t, nil)
	ff, f := fakeFirefly(t, "secret-token")
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_url": ff.URL, "firefly_token": "secret-token"})
	_, _, lid := alicePlace(a)

	// no account chosen: nothing goes to Firefly
	out := a.expect(201, a.alice, "POST", "/api/v1/leases/"+lid+"/payments", map[string]any{"date": today(), "amount": 200000, "money": false})
	if out["firefly"] != nil {
		t.Fatalf("nothing should be booked without an account: %v", out["firefly"])
	}
	if n := len(f.Booked()); n != 0 {
		t.Fatalf("%d transactions in Firefly, want 0", n)
	}

	// with an account: a deposit with the tenant as its source
	out = a.expect(201, a.alice, "POST", "/api/v1/leases/"+lid+"/payments", map[string]any{"date": today(), "amount": 200000, "money": false, "firefly_account": "8", "note": "cash in hand"})
	ff1, _ := out["firefly"].(map[string]any)
	if ff1 == nil || ff1["ok"] != true || ff1["tx_id"] != "42" {
		t.Fatalf("expected the deposit booked, got %v", out["firefly"])
	}
	// the payment remembers the transaction it was booked as
	payment := out["payment"].(map[string]any)
	if payment["firefly_tx_ref"] != "42" {
		t.Fatalf("the payment should carry the transaction id, got %v", payment["firefly_tx_ref"])
	}
	tx := f.Booked()
	if len(tx) != 1 {
		t.Fatalf("%d transactions in Firefly, want 1", len(tx))
	}
	got := tx[0]
	// the transaction carries the payment's external id, the Pocket Money pattern
	if got.ExternalID != "rentals:payment:"+id(payment) {
		t.Fatalf("external_id wrong: %q", got.ExternalID)
	}
	// the date carries the booking time, not just the day
	if got.Type != "deposit" || !strings.HasPrefix(got.Date, today()+" ") || len(got.Date) != 19 || got.Amount != "2000.00" {
		t.Fatalf("deposit wrong: %+v", got)
	}
	if got.Description != "Rental Income" || got.SourceName != "Ana Marić" || got.DestinationID != "8" {
		t.Fatalf("source, destination or description wrong: %+v", got)
	}
	for _, want := range []string{"- Tenant: Ana Marić", "- Email: ana@example.com", "- Phone: +385 91 234 5678", "Linden Court", "Flat 1", "*Added by Pocket Rentals*"} {
		if !strings.Contains(got.Notes, want) {
			t.Fatalf("notes missing %q:\n%s", want, got.Notes)
		}
	}
	if strings.Contains(got.Notes, "From Pocket Rentals") {
		t.Fatalf("the notes should not carry the app link:\n%s", got.Notes)
	}
	if strings.Contains(got.Notes, "cash in hand") {
		t.Fatalf("the notes should not carry the payment note:\n%s", got.Notes)
	}
	if !strings.HasSuffix(got.Notes, "\n\n*Added by Pocket Rentals*") {
		t.Fatalf("the disclaimer should be the last line, after a blank one:\n%s", got.Notes)
	}

	// a refused deposit carries Firefly's own reason, not just the code
	out = a.expect(201, a.alice, "POST", "/api/v1/leases/"+lid+"/payments", map[string]any{"date": today(), "amount": 200000, "money": false, "firefly_account": "bad"})
	ff2, _ := out["firefly"].(map[string]any)
	if ff2 == nil || ff2["ok"] != false {
		t.Fatalf("expected the booking to fail, got %v", out["firefly"])
	}
	if msg, _ := ff2["error"].(string); !strings.Contains(msg, "HTTP 422") || !strings.Contains(msg, "destination id") {
		t.Fatalf("the error should carry Firefly's reason, got %q", msg)
	}
	if n := len(f.Booked()); n != 1 {
		t.Fatalf("%d transactions in Firefly, want the refused one left out", n)
	}
}

func TestFireflyOptions(t *testing.T) {
	a := newApp(t, nil)

	// not set up: say what to do
	a.expect(400, a.alice, "GET", "/api/v1/firefly/categories", nil)
	a.expect(400, a.alice, "GET", "/api/v1/firefly/tags", nil)

	ff, _ := fakeFirefly(t, "secret-token")
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_url": ff.URL, "firefly_token": "secret-token"})

	cats := a.list(a.alice, "/api/v1/firefly/categories")
	if len(cats) != 2 {
		t.Fatalf("%d categories, want 2", len(cats))
	}
	c0 := cats[0].(map[string]any)
	if c0["name"] != "Rent" || c0["id"] != "3" {
		t.Fatalf("category not parsed: %v", c0)
	}

	tags := a.list(a.alice, "/api/v1/firefly/tags")
	if len(tags) != 2 {
		t.Fatalf("%d tags, want 2", len(tags))
	}
	t0 := tags[0].(map[string]any)
	if t0["name"] != "rental" || t0["id"] != "5" {
		t.Fatalf("tag not parsed: %v", t0)
	}
}

func TestFireflyBookingSettings(t *testing.T) {
	a := newApp(t, nil)
	ff, f := fakeFirefly(t, "secret-token")
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_url": ff.URL, "firefly_token": "secret-token"})

	// the description defaults to "Rental Income" until one is saved
	st := a.ok(a.alice, "GET", "/api/v1/settings", nil)
	if st["firefly_description"] != "Rental Income" {
		t.Fatalf("default description wrong: %v", st["firefly_description"])
	}
	if num(st, "firefly_category") != 0 {
		t.Fatalf("default category should be unset: %v", st["firefly_category"])
	}
	if tags, _ := st["firefly_tags"].([]any); len(tags) != 0 {
		t.Fatalf("default tags should be empty: %v", st["firefly_tags"])
	}

	_, _, lid := alicePlace(a)

	// with no description, category or tags saved: the defaults go out
	a.expect(201, a.alice, "POST", "/api/v1/leases/"+lid+"/payments", map[string]any{"date": today(), "amount": 50000, "money": false, "firefly_account": "7"})
	tx := f.Booked()
	if len(tx) != 1 {
		t.Fatalf("%d transactions in Firefly, want 1", len(tx))
	}
	if tx[0].Description != "Rental Income" || tx[0].CategoryID != 0 || len(tx[0].Tags) != 0 {
		t.Fatalf("defaults wrong: %+v", tx[0])
	}

	// save the description, category and tags; tags are cleaned up on save
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_description": "Rent money", "firefly_category": 3, "firefly_tags": []string{"rental", "rental ", "  "}})
	st = a.ok(a.alice, "GET", "/api/v1/settings", nil)
	if st["firefly_description"] != "Rent money" || num(st, "firefly_category") != 3 {
		t.Fatalf("settings not saved: %v", st)
	}
	tags, _ := st["firefly_tags"].([]any)
	if len(tags) != 1 || tags[0] != "rental" {
		t.Fatalf("tags should be trimmed and deduped: %v", st["firefly_tags"])
	}

	// the next booking takes description, category and tags from settings
	a.expect(201, a.alice, "POST", "/api/v1/leases/"+lid+"/payments", map[string]any{"date": today(), "amount": 60000, "money": false, "firefly_account": "7"})
	tx = f.Booked()
	if len(tx) != 2 {
		t.Fatalf("%d transactions in Firefly, want 2", len(tx))
	}
	if tx[1].Description != "Rent money" || tx[1].CategoryID != 3 || len(tx[1].Tags) != 1 || tx[1].Tags[0] != "rental" {
		t.Fatalf("settings not used on booking: %+v", tx[1])
	}
}

func TestFireflyPaymentSyncAndDelete(t *testing.T) {
	a := newApp(t, nil)
	ff, f := fakeFirefly(t, "secret-token")
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_url": ff.URL, "firefly_token": "secret-token"})
	_, _, lid := alicePlace(a)
	ctx := context.Background()
	uid := a.ids["Alice"]

	// book a payment in Firefly III
	out := a.expect(201, a.alice, "POST", "/api/v1/leases/"+lid+"/payments", map[string]any{"date": today(), "amount": 200000, "money": false, "firefly_account": "8"})
	pid := id(out["payment"].(map[string]any))
	p, err := a.st.GetPayment(ctx, uid, n(pid))
	if err != nil {
		t.Fatal(err)
	}
	if p.FireflyTxRef != "42" {
		t.Fatalf("the payment should remember the transaction, got %q", p.FireflyTxRef)
	}

	// the lease page links the payment to the transaction's page in Firefly
	lease := a.ok(a.alice, "GET", "/api/v1/leases/"+lid, nil)
	ps, _ := lease["payments"].([]any)
	found := false
	for _, item := range ps {
		pm := item.(map[string]any)
		if id(pm) != pid {
			continue
		}
		found = true
		if pm["firefly_url"] != ff.URL+"/transactions/show/42" {
			t.Fatalf("firefly_url wrong: %v", pm["firefly_url"])
		}
	}
	if !found {
		t.Fatal("the payment is not on the lease page")
	}

	// the links follow a public URL when one is set, so they open in the
	// browser even when the instance URL is an internal address
	a.ok(a.alice, "PUT", "/api/v1/settings", map[string]any{"firefly_public_url": "https://firefly.example.net"})
	lease = a.ok(a.alice, "GET", "/api/v1/leases/"+lid, nil)
	ps, _ = lease["payments"].([]any)
	found = false
	for _, item := range ps {
		pm := item.(map[string]any)
		if id(pm) != pid {
			continue
		}
		found = true
		if pm["firefly_url"] != "https://firefly.example.net/transactions/show/42" {
			t.Fatalf("firefly_url should follow the public URL: %v", pm["firefly_url"])
		}
	}
	if !found {
		t.Fatal("the payment is not on the lease page")
	}

	// editing the payment updates its transaction, the account stays
	out = a.ok(a.alice, "PUT", "/api/v1/payments/"+pid, map[string]any{"date": today(), "amount": 250000, "method": "cash"})
	if ff1, _ := out["firefly"].(map[string]any); ff1 == nil || ff1["ok"] != true {
		t.Fatalf("expected the transaction updated, got %v", out["firefly"])
	}
	ups := f.Updated()
	if len(ups) != 1 || ups[0].Amount != "2500.00" || ups[0].DestinationID != "" {
		t.Fatalf("the update did not reach Firefly right: %+v", ups)
	}
	// the edit carries the notes, and only date, amount and notes: what was
	// changed by hand in Firefly (description, category, tags, account) is
	// not overwritten
	if !strings.Contains(ups[0].Notes, "*Added by Pocket Rentals*") {
		t.Fatalf("the update should carry the notes: %+v", ups[0])
	}
	if ups[0].Description != "" || ups[0].CategoryID != 0 || len(ups[0].Tags) != 0 || ups[0].ExternalID != "" || ups[0].SourceName != "" {
		t.Fatalf("the edit should not re-send description, category, tags, external id or source: %+v", ups[0])
	}
	p, err = a.st.GetPayment(ctx, uid, n(pid))
	if err != nil {
		t.Fatal(err)
	}
	if p.FireflyTxRef != "42" {
		t.Fatalf("the edit should keep the transaction, got %q", p.FireflyTxRef)
	}

	// deleting it with ?firefly=1 removes the transaction there too
	a.ok(a.alice, "DELETE", "/api/v1/payments/"+pid+"?firefly=1", nil)
	if del := f.Deleted(); len(del) != 1 || del[0] != "42" {
		t.Fatalf("the transaction should be deleted in Firefly, saw %v", del)
	}

	// a transaction gone in Firefly: the edit notices and forgets it
	out = a.expect(201, a.alice, "POST", "/api/v1/leases/"+lid+"/payments", map[string]any{"date": today(), "amount": 100000, "money": false, "firefly_account": "8"})
	pid2 := id(out["payment"].(map[string]any))
	f.Forget("43")
	out = a.ok(a.alice, "PUT", "/api/v1/payments/"+pid2, map[string]any{"date": today(), "amount": 100000, "method": "bank"})
	if ff2, _ := out["firefly"].(map[string]any); ff2 == nil || ff2["ok"] != true || ff2["skipped"] != true {
		t.Fatalf("expected a skipped sync, got %v", out["firefly"])
	}
	p2, err := a.st.GetPayment(ctx, uid, n(pid2))
	if err != nil {
		t.Fatal(err)
	}
	if p2.FireflyTxRef != "" {
		t.Fatalf("the ref should be cleared, got %q", p2.FireflyTxRef)
	}

	// a payment that already has a transaction is never booked twice
	out = a.expect(201, a.alice, "POST", "/api/v1/leases/"+lid+"/payments", map[string]any{"date": today(), "amount": 150000, "money": false, "firefly_account": "8"})
	p3, err := a.st.GetPayment(ctx, uid, n(id(out["payment"].(map[string]any))))
	if err != nil {
		t.Fatal(err)
	}
	l3, err := a.st.GetLease(ctx, uid, p3.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	st, err := a.st.GetSettings(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if res := a.s.bookFireflyPayment(ctx, st, p3, l3, "8"); !res.OK || !res.Skipped {
		t.Fatalf("a booked payment should not book twice: %+v", res)
	}
	if len(f.Booked()) != 3 {
		t.Fatalf("%d transactions in Firefly, want 3", len(f.Booked()))
	}
}
