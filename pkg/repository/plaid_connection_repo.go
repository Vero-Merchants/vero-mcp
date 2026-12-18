package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/Vero-Receipts/vero-mcp/pkg/domain"
	"github.com/google/uuid"
)

// PlaidConnectionRepo removes a bank connection together with what it synced.
type PlaidConnectionRepo struct {
	BaseRepo
	dialect Dialect
}

func NewPlaidConnectionRepo(db *sql.DB, dialect Dialect) *PlaidConnectionRepo {
	return &PlaidConnectionRepo{
		BaseRepo: NewBaseRepo(db, dialect),
		dialect:  dialect,
	}
}

// DeleteConnection deletes, in one transaction, the user's plaid_items row
// rowID, the plaid_accounts rows of itemID, and the user's cached transactions
// on accountIDs. Receipt matches and suggestions on those transactions go with
// them, and a receipt left with no match of its own goes back to unmatched.
//
// beforeCommit runs after the deletes and before the commit; an error from it
// rolls everything back. The caller removes the Item at Plaid there, so the
// rows survive whenever Plaid keeps the Item: the row holds the only access
// token that can remove it.
//
// Returns how many transactions were deleted, or domain.ErrNotFound when the
// user has no such row.
func (r *PlaidConnectionRepo) DeleteConnection(
	ctx context.Context,
	userID, rowID uuid.UUID,
	itemID string,
	accountIDs []string,
	beforeCommit func() error,
) (int64, error) {
	tx, err := r.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit

	exec := func(what, query string, args ...any) (int64, error) {
		if r.dialect == DialectPostgres {
			var err error
			if query, err = sq.Dollar.ReplacePlaceholders(query); err != nil {
				return 0, fmt.Errorf("%s: %w", what, err)
			}
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", what, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("%s: %w", what, err)
		}
		return n, nil
	}

	n, err := exec("delete plaid item",
		`DELETE FROM plaid_items WHERE id = ? AND user_id = ?`, rowID.String(), userID.String())
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, domain.ErrNotFound
	}

	// item_id is Plaid's, unique across all users; the row above proved it is
	// this user's.
	if _, err := exec("delete plaid accounts",
		`DELETE FROM plaid_accounts WHERE item_id = ?`, itemID); err != nil {
		return 0, err
	}

	var removed int64
	if len(accountIDs) > 0 {
		where := `user_id = ? AND account_id IN (?` + strings.Repeat(", ?", len(accountIDs)-1) + `)`
		args := make([]any, 0, len(accountIDs)+1)
		args = append(args, userID.String())
		for _, id := range accountIDs {
			args = append(args, id)
		}
		doomed := `(SELECT transaction_id FROM transaction_cache WHERE ` + where + `)`

		// Spelled out because a schema need not cascade from transaction_cache;
		// the SQLite one doesn't. A 'recurring' match is a receipt carried
		// forward from another charge, so it doesn't make a receipt matched.
		if _, err := exec("unmatch receipts",
			`UPDATE receipts SET status = 'unmatched', updated_at = CURRENT_TIMESTAMP
			 WHERE id IN (
			     SELECT receipt_id FROM receipt_matches
			     WHERE match_method <> 'recurring' AND transaction_id IN `+doomed+`)
			   AND NOT EXISTS (
			     SELECT 1 FROM receipt_matches m
			     WHERE m.receipt_id = receipts.id
			       AND m.match_method <> 'recurring'
			       AND m.transaction_id NOT IN `+doomed+`)`,
			append(append([]any{}, args...), args...)...); err != nil {
			return 0, err
		}
		if _, err := exec("delete receipt matches",
			`DELETE FROM receipt_matches WHERE transaction_id IN `+doomed, args...); err != nil {
			return 0, err
		}
		if _, err := exec("delete receipt match suggestions",
			`DELETE FROM receipt_match_suggestions WHERE transaction_id IN `+doomed, args...); err != nil {
			return 0, err
		}
		if removed, err = exec("delete transactions",
			`DELETE FROM transaction_cache WHERE `+where, args...); err != nil {
			return 0, err
		}
	}

	if beforeCommit != nil {
		if err := beforeCommit(); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return removed, nil
}
