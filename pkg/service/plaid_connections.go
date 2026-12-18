package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"github.com/Vero-Receipts/vero-mcp/pkg/crypto"
	"github.com/Vero-Receipts/vero-mcp/pkg/domain"
	"github.com/google/uuid"
	plaid "github.com/plaid/plaid-go/v29/plaid"
)

// This file covers linking a bank and the health of the connections (Plaid
// Items) a user already has:
//
//   - AccountsWithStatus reports every Item with its status, including one
//     Plaid can't read, usually because the bank login expired.
//   - CreateUpdateLinkToken opens Plaid Link in update mode, which repairs a
//     broken connection in place.
//   - ExchangePublicToken refuses a second connection to accounts the user
//     already has, and RemoveDuplicateConnection clears up an existing one.
//     Plaid gives each connection its own account and transaction ids, so two
//     connections to the same card list every transaction twice.

// Connection statuses.
const (
	// ConnectionOK: Plaid reads the Item normally.
	ConnectionOK = "ok"
	// ConnectionLoginRequired: the user has to sign in to their bank again,
	// through Link in update mode.
	ConnectionLoginRequired = "login_required"
	// ConnectionError: Plaid can't read the Item for some other reason, often a
	// temporary one at the institution. Nothing the user can do in Link.
	ConnectionError = "error"
)

// PlaidConnection is one linked Item and whether Plaid can still read it.
type PlaidConnection struct {
	ItemID          string `json:"item_id"`
	InstitutionName string `json:"institution_name,omitempty"`
	Status          string `json:"status"`
	// Plaid's error_code when Status isn't ok, e.g. ITEM_LOGIN_REQUIRED.
	ErrorCode string `json:"error_code,omitempty"`
	// DuplicateOf is the item_id of an older, working connection to the same
	// bank that reaches the same accounts. Both sync the same cards, so every
	// transaction shows up twice; RemoveDuplicateConnection removes this one
	// and what it synced.
	DuplicateOf string `json:"duplicate_of,omitempty"`
	// The Item's accounts as last stored, filled only when Plaid couldn't list
	// them, so a broken connection can still be named ("Checking ••1234").
	// When Plaid can list them they are in the accounts list already.
	Accounts []PlaidConnectionAccount `json:"accounts,omitempty"`
}

// PlaidConnectionAccount is an account under a connection.
type PlaidConnectionAccount struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Mask    string `json:"mask,omitempty"`
	Type    string `json:"type,omitempty"`
	Subtype string `json:"subtype,omitempty"`
}

// AlreadyLinkedError: the bank login just linked reaches accounts the user
// already has through another connection. The new connection was removed at
// Plaid and not stored.
type AlreadyLinkedError struct {
	ItemID string // the existing connection
	Status string // its status; login_required means reconnect it instead
}

func (e *AlreadyLinkedError) Error() string {
	return "account already linked at this institution"
}

// ErrNotDuplicate: RemoveDuplicateConnection was asked to remove a connection
// that doesn't duplicate another one. Disconnecting a bank keeps its
// transactions; this path deletes them, so it is only for duplicates.
var ErrNotDuplicate = errors.New("plaid: connection is not a duplicate")

// connectionStatusFor maps a Plaid error_code to a connection status. The
// login_required codes are the ones Plaid resolves through Link update mode.
func connectionStatusFor(errorCode string) string {
	switch errorCode {
	case "":
		return ConnectionOK
	case "ITEM_LOGIN_REQUIRED",
		"PENDING_EXPIRATION",
		"PENDING_DISCONNECT",
		"INVALID_CREDENTIALS",
		"INVALID_MFA",
		"INVALID_UPDATED_USERNAME",
		"INSUFFICIENT_CREDENTIALS",
		"ITEM_LOCKED",
		"USER_SETUP_REQUIRED":
		return ConnectionLoginRequired
	default:
		return ConnectionError
	}
}

// plaidErrorDetail is Plaid's error body for an API error (error_type,
// error_code, error_message, request_id), or the error text otherwise. The
// SDK's own Error() is only the HTTP status. The body holds no credentials.
func plaidErrorDetail(err error) string {
	var plaidErr plaid.GenericOpenAPIError
	if errors.As(err, &plaidErr) && len(plaidErr.Body()) > 0 {
		body := string(plaidErr.Body())
		if len(body) > 500 {
			body = body[:500]
		}
		return body
	}
	return err.Error()
}

// itemState is what Plaid says about one stored Item right now.
type itemState struct {
	item          domain.PlaidItem
	accessToken   string
	institutionID string
	// readable: /accounts/get answered, and accounts are live. Otherwise
	// accounts are the ones last stored for the Item.
	readable  bool
	accounts  []PlaidConnectionAccount
	webhook   string
	errorCode string // Plaid's error for the Item; "" when there is none
	fetchErr  error  // why /accounts/get failed, when it did
}

func (st itemState) status() string {
	status := connectionStatusFor(st.errorCode)
	if !st.readable && status == ConnectionOK {
		// The call failed without Plaid naming an error: not a healthy Item.
		return ConnectionError
	}
	return status
}

func connectionAccount(a plaid.AccountBase) PlaidConnectionAccount {
	return PlaidConnectionAccount{
		ID:      a.GetAccountId(),
		Name:    a.GetName(),
		Mask:    a.GetMask(),
		Type:    string(a.GetType()),
		Subtype: string(a.GetSubtype()),
	}
}

// loadItems asks Plaid about each of the user's Items. An Item whose token
// can't be decrypted is skipped.
func (s *PlaidService) loadItems(ctx context.Context, userID uuid.UUID) ([]itemState, error) {
	items, err := s.itemRepo.FindByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}

	// Loaded on the first unreadable Item only.
	var stored map[string][]PlaidConnectionAccount
	storedFor := func(itemID string) []PlaidConnectionAccount {
		if stored == nil {
			stored = s.storedAccounts(ctx, userID)
		}
		return stored[itemID]
	}

	states := make([]itemState, 0, len(items))
	for _, item := range items {
		accessToken, err := crypto.DecryptToken(item.AccessToken, s.encryptionKey)
		if err != nil {
			slog.Error("decrypt access token", "error", err, "item_id", item.ItemID)
			continue
		}
		st := itemState{item: item, accessToken: accessToken}

		req := plaid.NewAccountsGetRequest(accessToken)
		resp, _, err := s.client.PlaidApi.AccountsGet(ctx).AccountsGetRequest(*req).Execute()
		if err != nil {
			st.fetchErr = err
			st.errorCode = plaidErrorCode(err)
			// /item/get still answers for an Item in an error state.
			institutionID, itemCode := s.itemDetails(ctx, accessToken)
			st.institutionID = institutionID
			if st.errorCode == "" {
				st.errorCode = itemCode
			}
			st.accounts = storedFor(item.ItemID)
		} else {
			st.readable = true
			respItem := resp.GetItem()
			st.institutionID = respItem.GetInstitutionId()
			st.webhook = respItem.GetWebhook()
			// Plaid can still list accounts for an Item that needs attention
			// soon (PENDING_EXPIRATION, for one); its error rides on the Item.
			if perr, ok := respItem.GetErrorOk(); ok && perr != nil {
				st.errorCode = perr.GetErrorCode()
			}
			for _, a := range resp.GetAccounts() {
				st.accounts = append(st.accounts, connectionAccount(a))
			}
		}
		states = append(states, st)
	}
	return states, nil
}

// storedAccounts is the user's plaid_accounts rows by item_id.
func (s *PlaidService) storedAccounts(ctx context.Context, userID uuid.UUID) map[string][]PlaidConnectionAccount {
	byItem := map[string][]PlaidConnectionAccount{}
	if s.accountRepo == nil {
		return byItem
	}
	rows, err := s.accountRepo.FindByUserID(ctx, userID)
	if err != nil {
		slog.Warn("plaid: load stored accounts", "error", err, "user_id", userID)
		return byItem
	}
	for _, a := range rows {
		byItem[a.ItemID] = append(byItem[a.ItemID], PlaidConnectionAccount{
			ID: a.AccountID, Name: a.Name, Mask: a.Mask, Type: a.Type, Subtype: a.Subtype,
		})
	}
	return byItem
}

// itemDetails is an Item's institution_id and error_code from /item/get.
func (s *PlaidService) itemDetails(ctx context.Context, accessToken string) (string, string) {
	req := plaid.NewItemGetRequest(accessToken)
	resp, _, err := s.client.PlaidApi.ItemGet(ctx).ItemGetRequest(*req).Execute()
	if err != nil {
		return "", plaidErrorCode(err)
	}
	item := resp.GetItem()
	code := ""
	if perr, ok := item.GetErrorOk(); ok && perr != nil {
		code = perr.GetErrorCode()
	}
	return item.GetInstitutionId(), code
}

// sameAccount reports whether two connections reach a common account: one
// with the same name and mask. Account ids can't be compared, since Plaid
// issues new ones for every connection.
func sameAccount(a, b []PlaidConnectionAccount) bool {
	seen := make(map[[2]string]bool, len(a))
	for _, acct := range a {
		seen[[2]string{acct.Name, acct.Mask}] = true
	}
	for _, acct := range b {
		if seen[[2]string{acct.Name, acct.Mask}] {
			return true
		}
	}
	return false
}

// duplicates maps the item_id of each connection that duplicates another to
// the item_id of the one it duplicates: an older connection to the same
// institution, reaching a common account, that Plaid reads normally. The
// original keeps the longer history and the receipts matched to it.
//
// While the older one is broken nothing is flagged: it gets reconnected first,
// and until then the newer one is the only one bringing in transactions.
func duplicates(states []itemState) map[string]string {
	order := make([]int, len(states))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return states[order[a]].item.CreatedAt.Before(states[order[b]].item.CreatedAt)
	})

	dup := map[string]string{}
	for pos, j := range order {
		candidate := states[j]
		for _, i := range order[:pos] {
			original := states[i]
			if dup[original.item.ItemID] != "" || original.status() != ConnectionOK {
				continue
			}
			if original.institutionID == "" || original.institutionID != candidate.institutionID {
				continue
			}
			if sameAccount(original.accounts, candidate.accounts) {
				dup[candidate.item.ItemID] = original.item.ItemID
				break
			}
		}
	}
	return dup
}

// ensureWebhook points an Item at s.webhookURL when it isn't already.
// Best-effort.
func (s *PlaidService) ensureWebhook(ctx context.Context, itemID, accessToken, current string) {
	if s.webhookURL == "" || current == s.webhookURL {
		return
	}
	req := plaid.NewItemWebhookUpdateRequest(accessToken)
	req.SetWebhook(s.webhookURL)
	if _, _, err := s.client.PlaidApi.ItemWebhookUpdate(ctx).ItemWebhookUpdateRequest(*req).Execute(); err != nil {
		slog.Warn("plaid: item webhook update failed",
			"item_id", itemID,
			"plaid_error_code", plaidErrorCode(err),
			"plaid_error", plaidErrorDetail(err),
		)
		return
	}
	slog.Info("plaid: registered item webhook", "item_id", itemID, "previous_webhook", current)
}

// institutionName looks up an institution's display name; "" when unknown.
func (s *PlaidService) institutionName(ctx context.Context, institutionID string) string {
	if institutionID == "" {
		return ""
	}
	req := plaid.NewInstitutionsGetByIdRequest(institutionID, []plaid.CountryCode{plaid.COUNTRYCODE_US})
	resp, _, err := s.client.PlaidApi.InstitutionsGetById(ctx).InstitutionsGetByIdRequest(*req).Execute()
	if err != nil {
		return ""
	}
	return resp.GetInstitution().Name
}

// GetAccounts returns the accounts Plaid can read; AccountsWithStatus also
// reports the connections behind them.
func (s *PlaidService) GetAccounts(ctx context.Context, userID uuid.UUID) ([]map[string]interface{}, error) {
	accounts, _, err := s.AccountsWithStatus(ctx, userID)
	return accounts, err
}

// AccountsWithStatus returns the user's readable accounts and every linked
// Item with its status, including the ones Plaid can't read.
func (s *PlaidService) AccountsWithStatus(ctx context.Context, userID uuid.UUID) ([]map[string]interface{}, []PlaidConnection, error) {
	states, err := s.loadItems(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	dup := duplicates(states)

	allAccounts := []map[string]interface{}{}
	connections := []PlaidConnection{}
	seen := make(map[string]bool)

	for _, st := range states {
		itemID := st.item.ItemID
		institutionName := s.institutionName(ctx, st.institutionID)
		conn := PlaidConnection{
			ItemID:          itemID,
			InstitutionName: institutionName,
			Status:          st.status(),
			ErrorCode:       st.errorCode,
			DuplicateOf:     dup[itemID],
		}

		if !st.readable {
			slog.Error("fetch accounts",
				"error", st.fetchErr,
				"item_id", itemID,
				"plaid_error_code", st.errorCode,
				"plaid_error", plaidErrorDetail(st.fetchErr),
			)
			conn.Accounts = st.accounts
			connections = append(connections, conn)
			continue
		}
		connections = append(connections, conn)

		s.ensureWebhook(ctx, itemID, st.accessToken, st.webhook)

		if institutionName == "" {
			institutionName = "Unknown Institution"
		}
		for _, acct := range st.accounts {
			if seen[acct.ID] {
				continue
			}
			seen[acct.ID] = true
			allAccounts = append(allAccounts, map[string]interface{}{
				"id":               acct.ID,
				"item_id":          itemID,
				"name":             acct.Name,
				"mask":             acct.Mask,
				"type":             acct.Type,
				"subtype":          acct.Subtype,
				"institution_name": institutionName,
			})
		}
	}
	return allAccounts, connections, nil
}

// ExchangePublicToken stores the Item Plaid Link just created and starts its
// first sync.
//
// When the new Item reaches an account the user already has through another
// connection, at the same institution, it is removed at Plaid and not stored,
// and the error is an *AlreadyLinkedError naming that connection. A broken
// connection is repaired through update mode instead.
func (s *PlaidService) ExchangePublicToken(ctx context.Context, userID uuid.UUID, publicToken string) (string, error) {
	req := plaid.NewItemPublicTokenExchangeRequest(publicToken)
	resp, _, err := s.client.PlaidApi.ItemPublicTokenExchange(ctx).ItemPublicTokenExchangeRequest(*req).Execute()
	if err != nil {
		slog.Error("plaid: exchange public token failed",
			"user_id", userID.String(),
			"plaid_error_code", plaidErrorCode(err),
			"plaid_error", plaidErrorDetail(err),
		)
		return "", fmt.Errorf("exchange public token: %w", err)
	}
	accessToken := resp.GetAccessToken()
	itemID := resp.GetItemId()

	// Until the Item is stored, this is the only copy of its access token.
	// Remove it at Plaid on every way out short of that, or it stays live and
	// billed with nothing able to reach it.
	stored := false
	defer func() {
		if !stored {
			_ = s.removeItem(context.WithoutCancel(ctx), itemID, accessToken)
		}
	}()

	acctReq := plaid.NewAccountsGetRequest(accessToken)
	acctResp, _, err := s.client.PlaidApi.AccountsGet(ctx).AccountsGetRequest(*acctReq).Execute()
	if err != nil {
		return "", fmt.Errorf("get accounts for new item: %w", err)
	}
	newItem := acctResp.GetItem()
	institutionID := newItem.GetInstitutionId()
	newAccounts := make([]PlaidConnectionAccount, 0, len(acctResp.GetAccounts()))
	for _, a := range acctResp.GetAccounts() {
		newAccounts = append(newAccounts, connectionAccount(a))
	}

	existing, err := s.loadItems(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("load existing items: %w", err)
	}
	for _, st := range existing {
		if institutionID != "" && st.institutionID == institutionID && sameAccount(st.accounts, newAccounts) {
			slog.Warn("plaid: duplicate item refused",
				"user_id", userID.String(),
				"institution_id", institutionID,
				"new_item_id", itemID,
				"existing_item_id", st.item.ItemID,
				"existing_status", st.status(),
			)
			return "", &AlreadyLinkedError{ItemID: st.item.ItemID, Status: st.status()}
		}
	}

	encrypted, err := crypto.EncryptToken(accessToken, s.encryptionKey)
	if err != nil {
		return "", fmt.Errorf("encrypt access token: %w", err)
	}
	if err := s.itemRepo.Create(ctx, &domain.PlaidItem{UserID: userID, ItemID: itemID, AccessToken: encrypted}); err != nil {
		return "", fmt.Errorf("store plaid item: %w", err)
	}
	stored = true

	// Best-effort from here: the Item is stored, and each of these is redone
	// by the next sync or read.
	s.storeAccounts(ctx, userID, itemID, acctResp.GetAccounts())
	if err := s.userRepo.SetBankConnected(ctx, userID, true); err != nil {
		slog.Error("set bank connected flag", "error", err, "user_id", userID)
	}
	s.ensureWebhook(ctx, itemID, accessToken, newItem.GetWebhook())

	// Sync in the background so the cache fills right away, without waiting
	// for a webhook.
	go func() {
		if _, err := s.ForceSyncForWebhook(context.Background(), itemID); err != nil {
			slog.Error("initial sync after token exchange", "error", err, "item_id", itemID)
		}
	}()

	slog.Info("plaid: linked item", "user_id", userID.String(), "item_id", itemID, "institution_id", institutionID)
	return itemID, nil
}

// RemoveDuplicateConnection removes a connection that duplicates another (see
// PlaidConnection.DuplicateOf): the Item at Plaid, its rows, and the
// transactions it synced, which the original has too. Receipts matched to
// those transactions go back to unmatched and are matched again, to the
// original's copies.
//
// domain.ErrNotFound unless the Item is the user's; ErrNotDuplicate unless it
// duplicates another connection right now.
func (s *PlaidService) RemoveDuplicateConnection(ctx context.Context, userID uuid.UUID, itemID string) error {
	states, err := s.loadItems(ctx, userID)
	if err != nil {
		return err
	}
	var target *itemState
	for i := range states {
		if states[i].item.ItemID == itemID {
			target = &states[i]
			break
		}
	}
	if target == nil {
		return domain.ErrNotFound
	}
	original := duplicates(states)[itemID]
	if original == "" {
		return ErrNotDuplicate
	}
	if s.connectionRepo == nil {
		return errors.New("plaid: removing connections is not configured")
	}

	// The accounts Plaid lists now, plus any stored for the Item before, so
	// transactions on an account Plaid no longer lists go too.
	ids := map[string]bool{}
	for _, a := range target.accounts {
		ids[a.ID] = true
	}
	for _, a := range s.storedAccounts(ctx, userID)[itemID] {
		ids[a.ID] = true
	}
	accountIDs := make([]string, 0, len(ids))
	for id := range ids {
		accountIDs = append(accountIDs, id)
	}
	sort.Strings(accountIDs)

	removed, err := s.connectionRepo.DeleteConnection(ctx, userID, target.item.ID, itemID, accountIDs, func() error {
		return s.removeItem(ctx, itemID, target.accessToken)
	})
	if err != nil {
		return fmt.Errorf("remove duplicate connection %s: %w", itemID, err)
	}

	slog.Info("plaid: removed duplicate connection",
		"user_id", userID.String(),
		"item_id", itemID,
		"duplicate_of", original,
		"transactions_removed", removed,
	)
	go s.rematchUnmatchedReceipts(context.Background(), userID)
	return nil
}

// CreateLinkToken mints a Plaid Link token for linking a new bank.
func (s *PlaidService) CreateLinkToken(ctx context.Context, userID uuid.UUID) (*plaid.LinkTokenCreateResponse, error) {
	req := s.newLinkTokenRequest(userID)
	req.SetProducts([]plaid.Products{plaid.PRODUCTS_TRANSACTIONS})
	return s.createLinkToken(ctx, userID, req, "create", "")
}

// CreateUpdateLinkToken mints a Plaid Link token in update mode for one of the
// user's Items: Link asks the user to sign in to that bank again and repairs
// the existing Item, with nothing to exchange afterwards. domain.ErrNotFound
// unless the Item is the user's own.
func (s *PlaidService) CreateUpdateLinkToken(ctx context.Context, userID uuid.UUID, itemID string) (*plaid.LinkTokenCreateResponse, error) {
	accessToken, err := s.userItemAccessToken(ctx, userID, itemID)
	if err != nil {
		return nil, err
	}
	// Update mode takes the access token instead of products.
	req := s.newLinkTokenRequest(userID)
	req.SetAccessToken(accessToken)
	return s.createLinkToken(ctx, userID, req, "update", itemID)
}

// newLinkTokenRequest is what every Link token has in common.
func (s *PlaidService) newLinkTokenRequest(userID uuid.UUID) *plaid.LinkTokenCreateRequest {
	req := plaid.NewLinkTokenCreateRequest(
		"Vero Receipts",
		"en",
		[]plaid.CountryCode{plaid.COUNTRYCODE_US},
		plaid.LinkTokenCreateRequestUser{ClientUserId: userID.String()},
	)
	if s.redirectURI != "" {
		req.SetRedirectUri(s.redirectURI)
	}
	if s.webhookURL != "" {
		req.SetWebhook(s.webhookURL)
	}
	return req
}

func (s *PlaidService) createLinkToken(ctx context.Context, userID uuid.UUID, req *plaid.LinkTokenCreateRequest, mode, itemID string) (*plaid.LinkTokenCreateResponse, error) {
	resp, _, err := s.client.PlaidApi.LinkTokenCreate(ctx).LinkTokenCreateRequest(*req).Execute()
	if err != nil {
		detail := plaidErrorDetail(err)
		slog.Error("plaid: create_link_token failed",
			"user_id", userID.String(),
			"mode", mode,
			"item_id", itemID,
			"redirect_uri", s.redirectURI,
			"plaid_error_code", plaidErrorCode(err),
			"plaid_error", detail,
		)
		return nil, fmt.Errorf("create link token: %w: %s", err, detail)
	}
	slog.Info("plaid: create_link_token success", "user_id", userID.String(), "mode", mode, "item_id", itemID)
	return &resp, nil
}

// userItemAccessToken returns the decrypted access token for the user's Item
// with this Plaid item_id, or domain.ErrNotFound — including when the Item
// exists but belongs to someone else.
func (s *PlaidService) userItemAccessToken(ctx context.Context, userID uuid.UUID, itemID string) (string, error) {
	items, err := s.itemRepo.FindByUserID(ctx, userID)
	if err != nil {
		return "", err
	}
	for _, item := range items {
		if item.ItemID != itemID {
			continue
		}
		accessToken, err := crypto.DecryptToken(item.AccessToken, s.encryptionKey)
		if err != nil {
			return "", fmt.Errorf("decrypt access token: %w", err)
		}
		return accessToken, nil
	}
	return "", domain.ErrNotFound
}
