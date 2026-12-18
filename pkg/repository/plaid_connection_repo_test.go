package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Vero-Receipts/vero-mcp/pkg/domain"
	"github.com/google/uuid"
)

// connectionFixture is one user with two connections to the same bank, "keep"
// and "dup", each with one account and one cached transaction. matched's only
// match is to dup's transaction. shared is matched to both transactions, and
// carried is matched to dup's and carried forward onto keep's.
type connectionFixture struct {
	db                       *sql.DB
	repo                     *PlaidConnectionRepo
	userID                   uuid.UUID
	dup                      *domain.PlaidItem
	matched, shared, carried uuid.UUID
}

func newConnectionFixture(t *testing.T) connectionFixture {
	t.Helper()
	ctx := context.Background()
	db := setupTestDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	items := NewPlaidItemRepo(db, DialectSQLite)
	accounts := NewPlaidAccountRepo(db, DialectSQLite)
	user, _ := seedPlaidItem(t, items, NewUserRepo(db, DialectSQLite), "item-keep")
	dup := &domain.PlaidItem{UserID: user.ID, ItemID: "item-dup", AccessToken: "enc-dup"}
	must(items.Create(ctx, dup))

	var txs []domain.Transaction
	for _, name := range []string{"keep", "dup"} {
		must(accounts.Upsert(ctx, &domain.PlaidAccount{
			AccountID: "acct-" + name, ItemID: "item-" + name, UserID: user.ID, Name: "Credit Card", Mask: "6222",
		}))
		txs = append(txs, domain.Transaction{
			UserID: user.ID, TransactionID: "tx-" + name, AccountID: "acct-" + name,
			Amount: 10, Date: "2026-11-30", Name: "City Of Lansing", Category: json.RawMessage(`[]`),
		})
	}
	_, err := NewTransactionCacheRepo(db, DialectSQLite).UpsertBatch(ctx, user.ID, txs)
	must(err)

	receipt := func(matches map[string]string) uuid.UUID {
		r := &domain.Receipt{UserID: user.ID, Source: "upload", Status: "matched", LineItems: json.RawMessage(`[]`)}
		must(NewReceiptRepo(db, DialectSQLite).Create(ctx, r))
		for txID, method := range matches {
			must(NewReceiptMatchRepo(db, DialectSQLite).Create(ctx, &domain.ReceiptMatch{
				ReceiptID: r.ID, TransactionID: txID, MatchMethod: method,
			}))
		}
		return r.ID
	}
	f := connectionFixture{
		db: db, repo: NewPlaidConnectionRepo(db, DialectSQLite), userID: user.ID, dup: dup,
		matched: receipt(map[string]string{"tx-dup": "auto"}),
		shared:  receipt(map[string]string{"tx-dup": "auto", "tx-keep": "manual"}),
		carried: receipt(map[string]string{"tx-dup": "auto", "tx-keep": "recurring"}),
	}
	_, err = db.Exec(`INSERT INTO receipt_match_suggestions (id, user_id, receipt_id, transaction_id, composite_score)
		VALUES ('s1', ?, ?, 'tx-dup', 0.7)`, user.ID.String(), f.matched.String())
	must(err)
	return f
}

func (f connectionFixture) wantCount(t *testing.T, want int, query string) {
	t.Helper()
	var n int
	if err := f.db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != want {
		t.Errorf("%s = %d, want %d", query, n, want)
	}
}

func (f connectionFixture) wantStatus(t *testing.T, name string, id uuid.UUID, want string) {
	t.Helper()
	r, err := NewReceiptRepo(f.db, DialectSQLite).FindByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != want {
		t.Errorf("%s receipt status = %q, want %q", name, r.Status, want)
	}
}

// wantUntouched checks that dup and everything hanging off it is still there.
func (f connectionFixture) wantUntouched(t *testing.T) {
	t.Helper()
	f.wantCount(t, 2, `SELECT count(*) FROM plaid_items`)
	f.wantCount(t, 2, `SELECT count(*) FROM plaid_accounts`)
	f.wantCount(t, 2, `SELECT count(*) FROM transaction_cache`)
	f.wantCount(t, 5, `SELECT count(*) FROM receipt_matches`)
	f.wantCount(t, 1, `SELECT count(*) FROM receipt_match_suggestions`)
	f.wantStatus(t, "matched", f.matched, "matched")
}

func TestPlaidConnectionRepo_DeletesConnectionAndItsTransactions(t *testing.T) {
	f := newConnectionFixture(t)

	called := false
	removed, err := f.repo.DeleteConnection(context.Background(), f.userID, f.dup.ID, "item-dup",
		[]string{"acct-dup", "acct-dup-closed"}, func() error { called = true; return nil })
	if err != nil {
		t.Fatalf("DeleteConnection: %v", err)
	}
	if !called {
		t.Error("beforeCommit must run")
	}
	if removed != 1 {
		t.Errorf("removed = %d transactions, want 1", removed)
	}

	for _, table := range []string{"plaid_items", "plaid_accounts"} {
		f.wantCount(t, 0, `SELECT count(*) FROM `+table+` WHERE item_id = 'item-dup'`)
		f.wantCount(t, 1, `SELECT count(*) FROM `+table+` WHERE item_id = 'item-keep'`)
	}
	f.wantCount(t, 0, `SELECT count(*) FROM transaction_cache WHERE transaction_id = 'tx-dup'`)
	f.wantCount(t, 1, `SELECT count(*) FROM transaction_cache WHERE transaction_id = 'tx-keep'`)
	f.wantCount(t, 0, `SELECT count(*) FROM receipt_matches WHERE transaction_id = 'tx-dup'`)
	f.wantCount(t, 2, `SELECT count(*) FROM receipt_matches WHERE transaction_id = 'tx-keep'`)
	f.wantCount(t, 0, `SELECT count(*) FROM receipt_match_suggestions`)

	f.wantStatus(t, "matched", f.matched, "unmatched")
	f.wantStatus(t, "shared", f.shared, "matched")
	f.wantStatus(t, "carried", f.carried, "unmatched")
}

// When Plaid won't remove the Item, nothing is deleted: the row keeps the only
// access token that can.
func TestPlaidConnectionRepo_RollsBackWhenBeforeCommitFails(t *testing.T) {
	f := newConnectionFixture(t)
	plaidDown := errors.New("plaid: item remove failed")
	_, err := f.repo.DeleteConnection(context.Background(), f.userID, f.dup.ID, "item-dup",
		[]string{"acct-dup"}, func() error { return plaidDown })
	if !errors.Is(err, plaidDown) {
		t.Fatalf("err = %v, want plaidDown", err)
	}
	f.wantUntouched(t)
}

func TestPlaidConnectionRepo_ScopesToUser(t *testing.T) {
	f := newConnectionFixture(t)
	_, err := f.repo.DeleteConnection(context.Background(), uuid.New(), f.dup.ID, "item-dup",
		[]string{"acct-dup"}, func() error { t.Error("must not reach Plaid"); return nil })
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	f.wantUntouched(t)
}
