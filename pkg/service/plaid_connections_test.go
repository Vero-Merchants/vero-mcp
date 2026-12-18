package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Vero-Receipts/vero-mcp/pkg/domain"
	"github.com/google/uuid"
	plaid "github.com/plaid/plaid-go/v29/plaid"
)

// plaidRouter answers Plaid calls from per-path handlers and records each call
// with its decoded JSON body.
type plaidRouter struct {
	routes map[string]func(body map[string]any) (int, any)
	calls  []plaidCall
}

type plaidCall struct {
	path string
	body map[string]any
}

func (p *plaidRouter) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		p.calls = append(p.calls, plaidCall{path: r.URL.Path, body: body})

		route, ok := p.routes[r.URL.Path]
		if !ok {
			t.Errorf("unexpected plaid call: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		status, resp := route(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func (p *plaidRouter) callsTo(path string) []plaidCall {
	var out []plaidCall
	for _, c := range p.calls {
		if c.path == path {
			out = append(out, c)
		}
	}
	return out
}

func itemErrorBody(code string) map[string]any {
	return map[string]any{
		"error_type":      "ITEM_ERROR",
		"error_code":      code,
		"error_message":   "the login details of this item have changed",
		"display_message": nil,
		"request_id":      "req-err",
	}
}

func accountsBody(itemID, institutionID, webhook string, accounts ...map[string]any) map[string]any {
	return map[string]any{
		"accounts": accounts,
		"item": map[string]any{
			"item_id":        itemID,
			"institution_id": institutionID,
			"webhook":        webhook,
			"error":          nil,
		},
		"request_id": "req-1",
	}
}

type connItemRepo struct {
	items   []domain.PlaidItem
	created []domain.PlaidItem
	lookups chan string // optional; item_ids looked up, which is how a sync starts
}

func (r *connItemRepo) Create(_ context.Context, item *domain.PlaidItem) error {
	r.created = append(r.created, *item)
	return nil
}
func (r *connItemRepo) FindByUserID(context.Context, uuid.UUID) ([]domain.PlaidItem, error) {
	return r.items, nil
}
func (r *connItemRepo) FindByItemID(_ context.Context, itemID string) (*domain.PlaidItem, error) {
	if r.lookups != nil {
		r.lookups <- itemID
	}
	return nil, domain.ErrNotFound
}
func (r *connItemRepo) UpdateSyncCursor(context.Context, uuid.UUID, string) error { return nil }
func (r *connItemRepo) Delete(context.Context, uuid.UUID) error                   { return nil }

type connAccountRepo struct {
	accounts []domain.PlaidAccount
	upserted []domain.PlaidAccount
}

func (r *connAccountRepo) Upsert(_ context.Context, a *domain.PlaidAccount) error {
	r.upserted = append(r.upserted, *a)
	return nil
}
func (r *connAccountRepo) FindByAccountID(context.Context, string) (*domain.PlaidAccount, error) {
	return nil, domain.ErrNotFound
}
func (r *connAccountRepo) FindByUserID(context.Context, uuid.UUID) ([]domain.PlaidAccount, error) {
	return r.accounts, nil
}

func newConnectionServiceForTest(ts *httptest.Server, items []domain.PlaidItem) *PlaidService {
	cfg := plaid.NewConfiguration()
	cfg.Servers = plaid.ServerConfigurations{{URL: ts.URL}}
	return &PlaidService{
		client:   plaid.NewAPIClient(cfg),
		itemRepo: &connItemRepo{items: items},
		userRepo: &stubPlaidUserRepo{},
		// encryptionKey empty: DecryptToken passes the token through as-is.
	}
}

// An Item Plaid can't read must be reported as needing a reconnect, named, and
// listed with its stored accounts.
func TestAccountsWithStatusReportsBrokenItem(t *testing.T) {
	router := &plaidRouter{routes: map[string]func(map[string]any) (int, any){
		"/accounts/get": func(body map[string]any) (int, any) {
			if body["access_token"] == "token-broken" {
				return http.StatusBadRequest, itemErrorBody("ITEM_LOGIN_REQUIRED")
			}
			return http.StatusOK, accountsBody("item-ok", "ins_ok", "",
				map[string]any{"account_id": "acct-ok", "name": "Checking", "mask": "1111", "type": "depository", "subtype": "checking"})
		},
		"/item/get": func(map[string]any) (int, any) {
			return http.StatusOK, map[string]any{
				"item": map[string]any{
					"item_id":        "item-broken",
					"institution_id": "ins_broken",
					"webhook":        "",
					"error":          itemErrorBody("ITEM_LOGIN_REQUIRED"),
				},
				"request_id": "req-2",
			}
		},
		"/institutions/get_by_id": func(body map[string]any) (int, any) {
			name := "Good Bank"
			if body["institution_id"] == "ins_broken" {
				name = "Robinhood"
			}
			return http.StatusOK, map[string]any{
				"institution": map[string]any{"institution_id": body["institution_id"], "name": name},
				"request_id":  "req-3",
			}
		},
	}}
	ts := router.server(t)
	defer ts.Close()

	svc := newConnectionServiceForTest(ts, []domain.PlaidItem{
		{ID: uuid.New(), ItemID: "item-ok", AccessToken: "token-ok"},
		{ID: uuid.New(), ItemID: "item-broken", AccessToken: "token-broken"},
	})
	svc.accountRepo = &connAccountRepo{accounts: []domain.PlaidAccount{
		{AccountID: "acct-ok", ItemID: "item-ok", Name: "Checking", Mask: "1111"},
		{AccountID: "acct-broken", ItemID: "item-broken", Name: "Robinhood Credit Card", Mask: "6222"},
	}}

	accounts, connections, err := svc.AccountsWithStatus(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("AccountsWithStatus: %v", err)
	}

	if len(accounts) != 1 || accounts[0]["id"] != "acct-ok" || accounts[0]["institution_name"] != "Good Bank" {
		t.Errorf("accounts = %v, want only the readable acct-ok at Good Bank", accounts)
	}
	if len(connections) != 2 {
		t.Fatalf("connections = %+v, want 2", connections)
	}
	if ok := connections[0]; ok.ItemID != "item-ok" || ok.Status != ConnectionOK || len(ok.Accounts) != 0 {
		t.Errorf("healthy connection = %+v", ok)
	}
	broken := connections[1]
	if broken.ItemID != "item-broken" ||
		broken.Status != ConnectionLoginRequired ||
		broken.ErrorCode != "ITEM_LOGIN_REQUIRED" ||
		broken.InstitutionName != "Robinhood" {
		t.Errorf("broken connection = %+v", broken)
	}
	if len(broken.Accounts) != 1 || broken.Accounts[0].Mask != "6222" {
		t.Errorf("broken connection accounts = %+v, want the stored ••6222", broken.Accounts)
	}
}

// Existing Items that don't point at our webhook get moved over; ones that do
// are left alone.
func TestAccountsWithStatusRegistersWebhook(t *testing.T) {
	const hook = "https://api.example.com/api/webhooks/plaid"
	router := &plaidRouter{routes: map[string]func(map[string]any) (int, any){
		"/accounts/get": func(body map[string]any) (int, any) {
			if body["access_token"] == "token-set" {
				return http.StatusOK, accountsBody("item-set", "", hook)
			}
			return http.StatusOK, accountsBody("item-none", "", "")
		},
		"/item/webhook/update": func(map[string]any) (int, any) {
			return http.StatusOK, map[string]any{"item": map[string]any{}, "request_id": "req-4"}
		},
	}}
	ts := router.server(t)
	defer ts.Close()

	svc := newConnectionServiceForTest(ts, []domain.PlaidItem{
		{ID: uuid.New(), ItemID: "item-none", AccessToken: "token-none"},
		{ID: uuid.New(), ItemID: "item-set", AccessToken: "token-set"},
	})
	svc.webhookURL = hook

	if _, _, err := svc.AccountsWithStatus(context.Background(), uuid.New()); err != nil {
		t.Fatalf("AccountsWithStatus: %v", err)
	}

	updates := router.callsTo("/item/webhook/update")
	if len(updates) != 1 {
		t.Fatalf("webhook updates = %d, want 1 (only the Item without our webhook)", len(updates))
	}
	if updates[0].body["access_token"] != "token-none" || updates[0].body["webhook"] != hook {
		t.Errorf("webhook update body = %v", updates[0].body)
	}
}

// New links ask for transactions and carry the webhook. Update mode is only
// for the caller's own Items, and sends the access token in place of products.
func TestCreateLinkToken(t *testing.T) {
	const hook = "https://api.example.com/api/webhooks/plaid"
	router := &plaidRouter{routes: map[string]func(map[string]any) (int, any){
		"/link/token/create": func(map[string]any) (int, any) {
			return http.StatusOK, map[string]any{
				"link_token": "link-1",
				"expiration": "2030-01-01T00:00:00Z",
				"request_id": "req-5",
			}
		},
	}}
	ts := router.server(t)
	defer ts.Close()

	svc := newConnectionServiceForTest(ts, []domain.PlaidItem{
		{ID: uuid.New(), ItemID: "item-1", AccessToken: "token-1"},
	})
	svc.webhookURL = hook
	ctx := context.Background()

	if _, err := svc.CreateUpdateLinkToken(ctx, uuid.New(), "item-someone-else"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown item: err = %v, want ErrNotFound", err)
	}
	if len(router.calls) != 0 {
		t.Fatalf("unknown item reached Plaid: %v", router.calls)
	}

	resp, err := svc.CreateLinkToken(ctx, uuid.New())
	if err != nil || resp.GetLinkToken() != "link-1" {
		t.Fatalf("new link: resp = %v, err = %v", resp, err)
	}
	created := router.callsTo("/link/token/create")[0].body
	if created["webhook"] != hook || created["products"] == nil || created["access_token"] != nil {
		t.Errorf("new link body = %v, want products + webhook and no access_token", created)
	}

	if _, err := svc.CreateUpdateLinkToken(ctx, uuid.New(), "item-1"); err != nil {
		t.Fatalf("update mode: %v", err)
	}
	update := router.callsTo("/link/token/create")[1].body
	if update["access_token"] != "token-1" || update["webhook"] != hook {
		t.Errorf("update body = %v, want access_token token-1 and the webhook", update)
	}
	if _, hasProducts := update["products"]; hasProducts {
		t.Errorf("update mode must not send products, got %v", update["products"])
	}
}

func TestConnectionStatusFor(t *testing.T) {
	cases := map[string]string{
		"":                           ConnectionOK,
		"ITEM_LOGIN_REQUIRED":        ConnectionLoginRequired,
		"PENDING_EXPIRATION":         ConnectionLoginRequired,
		"INSTITUTION_DOWN":           ConnectionError,
		"INVALID_ACCESS_TOKEN":       ConnectionError,
		"INSTITUTION_NOT_RESPONDING": ConnectionError,
	}
	for code, want := range cases {
		if got := connectionStatusFor(code); got != want {
			t.Errorf("connectionStatusFor(%q) = %q, want %q", code, got, want)
		}
	}
}
