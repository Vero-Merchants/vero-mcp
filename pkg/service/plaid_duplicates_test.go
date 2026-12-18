package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Vero-Receipts/vero-mcp/pkg/domain"
	"github.com/google/uuid"
)

// The scenario behind duplicate connections: Robinhood's original connection
// (item-orig) broke, the user linked Robinhood again (item-new), and the
// original was later repaired, so both sync the same credit card.

var (
	origCreated = time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	newCreated  = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
)

func creditCard(id string) map[string]any {
	return map[string]any{"account_id": id, "name": "Credit Card", "mask": "6222", "type": "credit", "subtype": "credit card"}
}

// robinhoodRouter answers for two Robinhood Items. brokenOrig makes the
// original's /accounts/get fail with ITEM_LOGIN_REQUIRED.
func robinhoodRouter(brokenOrig bool) *plaidRouter {
	return &plaidRouter{routes: map[string]func(map[string]any) (int, any){
		"/accounts/get": func(body map[string]any) (int, any) {
			switch body["access_token"] {
			case "token-orig":
				if brokenOrig {
					return http.StatusBadRequest, itemErrorBody("ITEM_LOGIN_REQUIRED")
				}
				return http.StatusOK, accountsBody("item-orig", "ins_robinhood", "", creditCard("acct-orig"))
			case "token-new":
				return http.StatusOK, accountsBody("item-new", "ins_robinhood", "", creditCard("acct-new"))
			case "token-other":
				return http.StatusOK, accountsBody("item-other", "ins_chase", "",
					map[string]any{"account_id": "acct-chase", "name": "Checking", "mask": "1111"})
			}
			return http.StatusBadRequest, itemErrorBody("INVALID_ACCESS_TOKEN")
		},
		"/item/get": func(map[string]any) (int, any) {
			return http.StatusOK, map[string]any{
				"item": map[string]any{
					"item_id":        "item-orig",
					"institution_id": "ins_robinhood",
					"webhook":        "",
					"error":          itemErrorBody("ITEM_LOGIN_REQUIRED"),
				},
				"request_id": "req-item",
			}
		},
		"/institutions/get_by_id": func(body map[string]any) (int, any) {
			return http.StatusOK, map[string]any{
				"institution": map[string]any{"institution_id": body["institution_id"], "name": "Robinhood"},
				"request_id":  "req-inst",
			}
		},
		"/item/remove": func(map[string]any) (int, any) {
			return http.StatusOK, map[string]any{"request_id": "req-remove"}
		},
	}}
}

func robinhoodItems() []domain.PlaidItem {
	// Newest first, as the repo may return them: order must come from CreatedAt.
	return []domain.PlaidItem{
		{ID: uuid.New(), ItemID: "item-new", AccessToken: "token-new", CreatedAt: newCreated},
		{ID: uuid.New(), ItemID: "item-orig", AccessToken: "token-orig", CreatedAt: origCreated},
	}
}

func TestAccountsWithStatusFlagsDuplicateConnection(t *testing.T) {
	router := robinhoodRouter(false)
	ts := router.server(t)
	defer ts.Close()
	svc := newConnectionServiceForTest(ts, robinhoodItems())

	_, connections, err := svc.AccountsWithStatus(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("AccountsWithStatus: %v", err)
	}
	got := map[string]PlaidConnection{}
	for _, c := range connections {
		got[c.ItemID] = c
	}
	if got["item-new"].DuplicateOf != "item-orig" {
		t.Errorf("item-new duplicate_of = %q, want item-orig (the older one is kept)", got["item-new"].DuplicateOf)
	}
	if got["item-orig"].DuplicateOf != "" {
		t.Errorf("item-orig must not be flagged, got duplicate_of %q", got["item-orig"].DuplicateOf)
	}
}

// Until the original is repaired, the newer connection is the only one
// bringing in transactions, so it isn't flagged.
func TestAccountsWithStatusWaitsForBrokenOriginal(t *testing.T) {
	router := robinhoodRouter(true)
	ts := router.server(t)
	defer ts.Close()
	svc := newConnectionServiceForTest(ts, robinhoodItems())
	svc.accountRepo = &connAccountRepo{accounts: []domain.PlaidAccount{
		{AccountID: "acct-orig", ItemID: "item-orig", Name: "Credit Card", Mask: "6222"},
	}}

	_, connections, err := svc.AccountsWithStatus(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("AccountsWithStatus: %v", err)
	}
	for _, c := range connections {
		if c.DuplicateOf != "" {
			t.Errorf("%s flagged as duplicate of %s while the original is broken", c.ItemID, c.DuplicateOf)
		}
	}
}

func exchangeRoute(itemID, token string) func(map[string]any) (int, any) {
	return func(map[string]any) (int, any) {
		return http.StatusOK, map[string]any{"access_token": token, "item_id": itemID, "request_id": "req-x"}
	}
}

// Re-linking a bank whose existing connection is broken must be refused, and the new Item removed at Plaid.
func TestExchangePublicTokenRefusesDuplicateOfBrokenConnection(t *testing.T) {
	router := robinhoodRouter(true)
	router.routes["/item/public_token/exchange"] = exchangeRoute("item-new", "token-new")
	ts := router.server(t)
	defer ts.Close()

	items := &connItemRepo{items: []domain.PlaidItem{
		{ID: uuid.New(), ItemID: "item-orig", AccessToken: "token-orig", CreatedAt: origCreated},
	}}
	svc := newConnectionServiceForTest(ts, nil)
	svc.itemRepo = items
	svc.accountRepo = &connAccountRepo{accounts: []domain.PlaidAccount{
		{AccountID: "acct-orig", ItemID: "item-orig", Name: "Credit Card", Mask: "6222"},
	}}

	_, err := svc.ExchangePublicToken(context.Background(), uuid.New(), "public-x")
	var linked *AlreadyLinkedError
	if !errors.As(err, &linked) {
		t.Fatalf("err = %v, want *AlreadyLinkedError", err)
	}
	if linked.ItemID != "item-orig" || linked.Status != ConnectionLoginRequired {
		t.Errorf("AlreadyLinkedError = %+v, want item-orig / login_required", linked)
	}
	if len(items.created) != 0 {
		t.Errorf("stored %+v; a duplicate must not be stored", items.created)
	}
	removes := router.callsTo("/item/remove")
	if len(removes) != 1 || removes[0].body["access_token"] != "token-new" {
		t.Errorf("item/remove calls = %v, want one for token-new", removes)
	}
}

func TestExchangePublicTokenStoresNewBank(t *testing.T) {
	router := robinhoodRouter(false)
	router.routes["/item/public_token/exchange"] = exchangeRoute("item-other", "token-other")
	ts := router.server(t)
	defer ts.Close()

	items := &connItemRepo{lookups: make(chan string, 1), items: []domain.PlaidItem{
		{ID: uuid.New(), ItemID: "item-orig", AccessToken: "token-orig", CreatedAt: origCreated},
	}}
	synced := items.lookups
	accounts := &connAccountRepo{}
	users := &bankConnectedRecorder{}
	svc := newConnectionServiceForTest(ts, nil)
	svc.itemRepo = items
	svc.accountRepo = accounts
	svc.userRepo = users

	userID := uuid.New()
	itemID, err := svc.ExchangePublicToken(context.Background(), userID, "public-x")
	if err != nil || itemID != "item-other" {
		t.Fatalf("ExchangePublicToken = %q, %v", itemID, err)
	}
	if len(items.created) != 1 || items.created[0].ItemID != "item-other" ||
		items.created[0].UserID != userID || items.created[0].AccessToken != "token-other" {
		t.Errorf("created = %+v", items.created)
	}
	if len(accounts.upserted) != 1 || accounts.upserted[0].Mask != "1111" || accounts.upserted[0].ItemID != "item-other" {
		t.Errorf("upserted accounts = %+v", accounts.upserted)
	}
	if !users.connected {
		t.Error("user not marked bank-connected")
	}
	select {
	case got := <-synced:
		if got != "item-other" {
			t.Errorf("initial sync for %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Error("initial sync never started")
	}
	if n := len(router.callsTo("/item/remove")); n != 0 {
		t.Errorf("item/remove called %d times for a stored Item", n)
	}
}

type bankConnectedRecorder struct {
	stubPlaidUserRepo
	connected bool
}

func (r *bankConnectedRecorder) SetBankConnected(_ context.Context, _ uuid.UUID, connected bool) error {
	r.connected = connected
	return nil
}

// rematchRecorder reports each user whose receipts get matched again.
type rematchRecorder struct {
	*fakeReceiptRepo
	users chan uuid.UUID
}

func (r *rematchRecorder) FindUnmatchedValid(_ context.Context, userID uuid.UUID) ([]domain.Receipt, error) {
	r.users <- userID
	return nil, nil
}

func newRematchRecorder() (*ReceiptService, chan uuid.UUID) {
	users := make(chan uuid.UUID, 1)
	repo := &rematchRecorder{fakeReceiptRepo: newFakeReceiptRepo(), users: users}
	return NewReceiptService(repo, nil, &stubTxCacheRepo{}, nil, nil, nil, nil, nil, nil, ""), users
}

// fakeConnectionRepo records DeleteConnection and runs beforeCommit the way the real
// store does: an error from it means nothing was deleted.
type fakeConnectionRepo struct {
	calls      int
	rowID      uuid.UUID
	itemID     string
	accountIDs []string
}

func (f *fakeConnectionRepo) DeleteConnection(_ context.Context, _, rowID uuid.UUID, itemID string, accountIDs []string, beforeCommit func() error) (int64, error) {
	f.calls++
	if err := beforeCommit(); err != nil {
		return 0, err
	}
	f.rowID, f.itemID, f.accountIDs = rowID, itemID, accountIDs
	return 3, nil
}

func TestRemoveDuplicateConnection(t *testing.T) {
	router := robinhoodRouter(false)
	ts := router.server(t)
	defer ts.Close()

	items := robinhoodItems()
	store := &fakeConnectionRepo{}
	receipts, rematched := newRematchRecorder()
	svc := newConnectionServiceForTest(ts, items)
	svc.connectionRepo = store
	// An account Plaid no longer lists for the duplicate still has transactions.
	svc.accountRepo = &connAccountRepo{accounts: []domain.PlaidAccount{
		{AccountID: "acct-new-closed", ItemID: "item-new", Name: "Old Card", Mask: "0001"},
		{AccountID: "acct-orig", ItemID: "item-orig", Name: "Credit Card", Mask: "6222"},
	}}
	svc.receiptSvc = receipts
	ctx := context.Background()
	userID := uuid.New()

	if err := svc.RemoveDuplicateConnection(ctx, userID, "item-orig"); !errors.Is(err, ErrNotDuplicate) {
		t.Fatalf("removing the original: err = %v, want ErrNotDuplicate", err)
	}
	if err := svc.RemoveDuplicateConnection(ctx, userID, "item-someone-else"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown item: err = %v, want ErrNotFound", err)
	}
	if store.calls != 0 || len(router.callsTo("/item/remove")) != 0 {
		t.Fatal("a refused removal reached the store or Plaid")
	}

	if err := svc.RemoveDuplicateConnection(ctx, userID, "item-new"); err != nil {
		t.Fatalf("RemoveDuplicateConnection: %v", err)
	}
	if store.itemID != "item-new" || store.rowID != items[0].ID {
		t.Errorf("deleted %s (row %s), want item-new (row %s)", store.itemID, store.rowID, items[0].ID)
	}
	if len(store.accountIDs) != 2 || store.accountIDs[0] != "acct-new" || store.accountIDs[1] != "acct-new-closed" {
		t.Errorf("account ids = %v, want [acct-new acct-new-closed]", store.accountIDs)
	}
	removes := router.callsTo("/item/remove")
	if len(removes) != 1 || removes[0].body["access_token"] != "token-new" {
		t.Errorf("item/remove calls = %v, want one for token-new", removes)
	}
	select {
	case got := <-rematched:
		if got != userID {
			t.Errorf("rematched %s, want %s", got, userID)
		}
	case <-time.After(2 * time.Second):
		t.Error("receipt rematch never started")
	}
}

// If Plaid won't remove the Item, nothing is deleted.
func TestRemoveDuplicateConnectionKeepsRowsWhenPlaidRefuses(t *testing.T) {
	router := robinhoodRouter(false)
	router.routes["/item/remove"] = func(map[string]any) (int, any) {
		return http.StatusInternalServerError, map[string]any{
			"error_type": "API_ERROR", "error_code": "INTERNAL_SERVER_ERROR", "error_message": "try again", "request_id": "req-500",
		}
	}
	ts := router.server(t)
	defer ts.Close()

	store := &fakeConnectionRepo{}
	svc := newConnectionServiceForTest(ts, robinhoodItems())
	svc.connectionRepo = store

	if err := svc.RemoveDuplicateConnection(context.Background(), uuid.New(), "item-new"); err == nil {
		t.Fatal("want an error when Plaid refuses")
	}
	if store.itemID != "" {
		t.Errorf("store committed a delete of %s", store.itemID)
	}
}

// If anything fails before the Item is stored, it is removed at Plaid: nothing
// else holds its access token.
func TestExchangePublicTokenRemovesItemItCannotStore(t *testing.T) {
	router := robinhoodRouter(false)
	router.routes["/item/public_token/exchange"] = exchangeRoute("item-gone", "token-unreadable")
	ts := router.server(t)
	defer ts.Close()

	svc := newConnectionServiceForTest(ts, nil)
	if _, err := svc.ExchangePublicToken(context.Background(), uuid.New(), "public-x"); err == nil {
		t.Fatal("want an error when the new Item can't be read")
	}
	removes := router.callsTo("/item/remove")
	if len(removes) != 1 || removes[0].body["access_token"] != "token-unreadable" {
		t.Errorf("item/remove calls = %v, want one for token-unreadable", removes)
	}
}
