package server

import (
	"bytes"
	"context"
	"encoding/json"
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
	OK    bool   `json:"ok"`
	TxID  string `json:"tx_id,omitempty"` // the transaction group id Firefly answered with
	Error string `json:"error,omitempty"`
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

func fireflyConnFor(st store.Settings) *fireflyConn {
	c := st.Conns["firefly"]
	if strings.TrimSpace(c.URL) == "" || strings.TrimSpace(c.Token) == "" {
		return nil
	}
	return &fireflyConn{base: strings.TrimRight(strings.TrimSpace(c.URL), "/"), token: strings.TrimSpace(c.Token), http: &http.Client{Timeout: 15 * time.Second}}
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
	return fmt.Errorf("HTTP %d: %s", res.StatusCode, msg)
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

// bookFireflyPayment records the rent as a deposit in Firefly III. The
// amount lands on the chosen asset account, with the tenant as its source,
// the tenant and property details in the notes, and the description,
// category and tags from the person's settings. Firefly wants the
// transaction wrapped in a "transactions" array (it supports splits).
func (s *Server) bookFireflyPayment(ctx context.Context, st store.Settings, p *store.Payment, l *store.Lease, accountID string) fireflyResult {
	c := fireflyConnFor(st)
	if c == nil {
		return fireflyResult{Error: "Firefly III is not set up (Settings > Connected apps)"}
	}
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
	// Firefly renders the notes as markdown: one "- " bullet per line,
	// the disclaimer in italics at the end.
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
	// Firefly stores the date as a datetime: send the booking time with it,
	// or the transaction lands at 00:00:00.
	tx := map[string]any{
		"type":           "deposit",
		"date":           p.Date + " " + time.Now().Format("15:04:05"),
		"amount":         fireflyAmount(p.Amount),
		"description":    firstNonEmpty(strings.TrimSpace(st.FireflyDescription), DefaultFireflyDescription),
		"source_name":    firstNonEmpty(who, "Tenant"),
		"destination_id": accountID,
		"notes":          clip(strings.Join(lines, "\n"), 1000),
	}
	if st.FireflyCategory > 0 {
		tx["category_id"] = st.FireflyCategory
	}
	if len(st.FireflyTags) > 0 {
		tx["tags"] = st.FireflyTags
	}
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
	return fireflyResult{OK: true, TxID: resp.Data.ID}
}
