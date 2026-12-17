package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/abjelosevic88/pocket-homelab-rentals/internal/store"
)

// ---- Firefly III ----
//
// Firefly III is no Pocket app: its connection is the instance URL and a
// personal access token saved in the person's settings (Conns["firefly"]).
// Rent recorded here can go in as a deposit transaction: the tenant is the
// source, the chosen asset account the destination.

type fireflyResult struct {
	OK      bool   `json:"ok"`
	TxID    string `json:"tx_id,omitempty"` // the transaction group id Firefly answered with
	Skipped bool   `json:"skipped,omitempty"`
	Error   string `json:"error,omitempty"`
}

// DefaultFireflyDescription is the description booked rents get until the
// person picks their own in the settings.
const DefaultFireflyDescription = "Rental Income"

// fireflyConn is a minimal Firefly III client. It is bearer-token JSON
// like the Pocket apps, but Firefly answers in JSON:API and its errors
// come as {"message": ..., "errors": {...}}, not the Pocket apps'
// {"error": ...} - so it gets its own small client.
type fireflyConn struct {
	base  string
	token string
	http  *http.Client
}

// newFireflyConn is a Firefly III connection for the given instance URL and
// token; nil when either is missing.
func newFireflyConn(base, token string) *fireflyConn {
	base, token = strings.TrimRight(strings.TrimSpace(base), "/"), strings.TrimSpace(token)
	if base == "" || token == "" {
		return nil
	}
	return &fireflyConn{base: base, token: token, http: &http.Client{Timeout: 15 * time.Second}}
}

func fireflyConnFor(st store.Settings) *fireflyConn {
	c := st.Conns["firefly"]
	return newFireflyConn(c.URL, c.Token)
}

func (c *fireflyConn) do(ctx context.Context, method, path string, q url.Values, body, v any) error {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return fireflyError(res)
	}
	if v == nil || res.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(v)
}

// fireflyStatusError carries Firefly's HTTP status, so a caller can tell a
// transaction that is no longer there from a request that failed.
type fireflyStatusError struct {
	Code int
	Msg  string
}

func (e *fireflyStatusError) Error() string { return e.Msg }

// fireflyNotFound says whether Firefly answered that the thing is gone.
func fireflyNotFound(err error) bool {
	var e *fireflyStatusError
	return errors.As(err, &e) && e.Code == http.StatusNotFound
}

// fireflyError turns Firefly's answer into something a person can act on:
// a 422 carries the validation message Firefly wrote.
func fireflyError(res *http.Response) error {
	var e struct {
		Message string              `json:"message"`
		Errors  map[string][]string `json:"errors"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4000))
	_ = json.Unmarshal(b, &e)
	msg := strings.TrimSpace(e.Message)
	keys := make([]string, 0, len(e.Errors))
	for k := range e.Errors {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := []string{}
	for _, k := range keys {
		parts = append(parts, k+": "+strings.Join(e.Errors[k], " "))
	}
	if len(parts) > 0 {
		if msg != "" {
			msg += ": "
		}
		msg += strings.Join(parts, "; ")
	}
	if msg == "" {
		msg = res.Status
	}
	return &fireflyStatusError{Code: res.StatusCode, Msg: fmt.Sprintf("HTTP %d: %s", res.StatusCode, msg)}
}

// fireflyAmount turns the cents the app stores into the decimal string
// Firefly III expects.
func fireflyAmount(cents int64) string {
	return strconv.FormatFloat(float64(cents)/100, 'f', 2, 64)
}

// handleFireflyAccounts lists the Firefly III asset accounts a rent can be
// booked onto. Firefly answers in its JSON:API shape: data[].attributes.
func (s *Server) handleFireflyAccounts(w http.ResponseWriter, r *http.Request) {
	c := fireflyConnFor(s.settingsOf(r.Context(), actorID(r.Context())))
	if c == nil {
		writeErr(w, http.StatusBadRequest, "set the Firefly III URL and a personal access token first (Settings > Connected apps)")
		return
	}
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Name         string `json:"name"`
				CurrencyCode string `json:"currency_code"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.do(r.Context(), http.MethodGet, "/api/v1/accounts", url.Values{"type": {"asset"}, "limit": {"1000"}}, nil, &resp); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(resp.Data))
	for _, a := range resp.Data {
		out = append(out, map[string]any{"id": a.ID, "name": a.Attributes.Name, "currency": a.Attributes.CurrencyCode})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleFireflyCategories lists the Firefly III categories the settings
// offer; Firefly renders a category's name under "name".
func (s *Server) handleFireflyCategories(w http.ResponseWriter, r *http.Request) {
	c := fireflyConnFor(s.settingsOf(r.Context(), actorID(r.Context())))
	if c == nil {
		writeErr(w, http.StatusBadRequest, "set the Firefly III URL and a personal access token first (Settings > Connected apps)")
		return
	}
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Name string `json:"name"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.do(r.Context(), http.MethodGet, "/api/v1/categories", url.Values{"limit": {"1000"}}, nil, &resp); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(resp.Data))
	for _, x := range resp.Data {
		out = append(out, map[string]any{"id": x.ID, "name": x.Attributes.Name})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleFireflyTags lists the Firefly III tags the settings offer; Firefly
// renders a tag's name under "tag", not "name".
func (s *Server) handleFireflyTags(w http.ResponseWriter, r *http.Request) {
	c := fireflyConnFor(s.settingsOf(r.Context(), actorID(r.Context())))
	if c == nil {
		writeErr(w, http.StatusBadRequest, "set the Firefly III URL and a personal access token first (Settings > Connected apps)")
		return
	}
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Tag string `json:"tag"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.do(r.Context(), http.MethodGet, "/api/v1/tags", url.Values{"limit": {"1000"}}, nil, &resp); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(resp.Data))
	for _, x := range resp.Data {
		out = append(out, map[string]any{"id": x.ID, "name": x.Attributes.Tag})
	}
	writeJSON(w, http.StatusOK, out)
}

// fireflyTxDate is the booking date with the time it was booked: Firefly
// stores a datetime, and a date alone lands at 00:00:00.
func fireflyTxDate(p *store.Payment) string {
	return p.Date + " " + time.Now().Format("15:04:05")
}

// fireflyPaymentNotes is what a booked rent carries in its notes: the
// tenant and property details, one "- " bullet per line (Firefly renders
// them as markdown), the disclaimer in italics at the end.
func fireflyPaymentNotes(l *store.Lease) string {
	who := tenantNames(l.Tenants)
	email, phone := "", ""
	for _, t := range l.Tenants {
		if email == "" {
			email = t.Email
		}
		if phone == "" {
			phone = t.Phone
		}
	}
	lines := []string{}
	if who != "" {
		lines = append(lines, "- Tenant: "+who)
	}
	if email != "" {
		lines = append(lines, "- Email: "+email)
	}
	if phone != "" {
		lines = append(lines, "- Phone: "+phone)
	}
	if pl := place(l.UnitName, l.PropertyName); pl != "" {
		lines = append(lines, "- Place: "+pl)
	}
	// a blank line keeps the disclaimer out of the bullet list in markdown
	lines = append(lines, "", "*Added by Pocket Rentals*")
	return clip(strings.Join(lines, "\n"), 1000)
}

// fireflyPaymentTx is the deposit a rent is booked as: the amount on the
// chosen asset account, the tenant as its source, the tenant and property
// details in the notes, and the description, category and tags from the
// person's settings.
func fireflyPaymentTx(st store.Settings, p *store.Payment, l *store.Lease) map[string]any {
	tx := map[string]any{
		"type":        "deposit",
		"date":        fireflyTxDate(p),
		"amount":      fireflyAmount(p.Amount),
		"description": firstNonEmpty(strings.TrimSpace(st.FireflyDescription), DefaultFireflyDescription),
		"source_name": firstNonEmpty(tenantNames(l.Tenants), "Tenant"),
		"notes":       fireflyPaymentNotes(l),
		"external_id": fmt.Sprintf("rentals:payment:%d", p.ID),
	}
	if st.FireflyCategory > 0 {
		tx["category_id"] = st.FireflyCategory
	}
	if len(st.FireflyTags) > 0 {
		tx["tags"] = st.FireflyTags
	}
	return tx
}

// bookFireflyPayment records the rent as a deposit in Firefly III and
// remembers the transaction on the payment, the way Pocket Money does: a
// payment that already has one is never booked twice. Firefly wants the
// transaction wrapped in a "transactions" array (it supports splits).
func (s *Server) bookFireflyPayment(ctx context.Context, st store.Settings, p *store.Payment, l *store.Lease, accountID string) fireflyResult {
	if p.FireflyTxRef != "" {
		return fireflyResult{OK: true, Skipped: true}
	}
	c := fireflyConnFor(st)
	if c == nil {
		return fireflyResult{Error: "Firefly III is not set up (Settings > Connected apps)"}
	}
	tx := fireflyPaymentTx(st, p, l)
	tx["destination_id"] = accountID
	body := map[string]any{"transactions": []map[string]any{tx}}
	var resp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := c.do(cctx, http.MethodPost, "/api/v1/transactions", nil, body, &resp); err != nil {
		return fireflyResult{Error: err.Error()}
	}
	p.FireflyTxRef = resp.Data.ID
	_ = s.store.UpdatePayment(ctx, p)
	return fireflyResult{OK: true, TxID: resp.Data.ID}
}

// syncPaymentFirefly carries an edited payment over to its Firefly III
// transaction. Only what the person edits here goes out - date, amount and
// notes - so the description, category, tags and account stay as they were
// booked, including anything changed by hand in Firefly: the request merges
// into the transaction that is there.
func (s *Server) syncPaymentFirefly(ctx context.Context, st store.Settings, p *store.Payment, l *store.Lease) fireflyResult {
	if p.FireflyTxRef == "" {
		return fireflyResult{OK: true, Skipped: true}
	}
	c := fireflyConnFor(st)
	if c == nil {
		return fireflyResult{Error: "Firefly III is not set up (Settings > Connected apps)"}
	}
	tx := map[string]any{
		"date":   fireflyTxDate(p),
		"amount": fireflyAmount(p.Amount),
		"notes":  fireflyPaymentNotes(l),
	}
	body := map[string]any{"transactions": []map[string]any{tx}}
	cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	err := c.do(cctx, http.MethodPut, "/api/v1/transactions/"+p.FireflyTxRef, nil, body, nil)
	if fireflyNotFound(err) {
		p.FireflyTxRef = ""
		_ = s.store.UpdatePayment(ctx, p)
		return fireflyResult{OK: true, Skipped: true}
	}
	if err != nil {
		return fireflyResult{Error: err.Error()}
	}
	return fireflyResult{OK: true, TxID: p.FireflyTxRef}
}

// unbookFirefly removes the Firefly III transaction a payment was booked as.
func (s *Server) unbookFirefly(ctx context.Context, st store.Settings, ref string) fireflyResult {
	if ref == "" {
		return fireflyResult{OK: true, Skipped: true}
	}
	c := fireflyConnFor(st)
	if c == nil {
		return fireflyResult{Error: "Firefly III is not set up (Settings > Connected apps)"}
	}
	cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	err := c.do(cctx, http.MethodDelete, "/api/v1/transactions/"+ref, nil, nil, nil)
	if fireflyNotFound(err) {
		return fireflyResult{OK: true, Skipped: true}
	}
	if err != nil {
		return fireflyResult{Error: err.Error()}
	}
	return fireflyResult{OK: true}
}
