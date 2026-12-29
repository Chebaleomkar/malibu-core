package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-006 §5.16 self-serve deletion: the ticket that proves a fresh sign-in,
// and the hold that stops a deleted sign-in from collecting free offers again.
// A hold row keeps a keyed hash and nothing else about the sign-in;
// sign_in_hold_accounts lists the accounts opened with one meanwhile.
const selfDeletionDDL = `
CREATE TABLE IF NOT EXISTS account_deletion_tickets (
	ticket_hash TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_account_deletion_tickets_account ON account_deletion_tickets(account_id);
CREATE TABLE IF NOT EXISTS deleted_sign_in_holds (
	sign_in_hash TEXT PRIMARY KEY,
	held_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_deleted_sign_in_holds_expires ON deleted_sign_in_holds(expires_at);
CREATE TABLE IF NOT EXISTS sign_in_hold_accounts (
	account_id TEXT PRIMARY KEY,
	expires_at INTEGER NOT NULL,
	restore_quota INTEGER NOT NULL DEFAULT 0 CHECK (restore_quota IN (0, 1))
);
CREATE INDEX IF NOT EXISTS idx_sign_in_hold_accounts_expires ON sign_in_hold_accounts(expires_at);
`

const signInHoldMargin = time.Minute

const deletionTicketLive = `ticket_hash = ? AND account_id = ? AND expires_at > ?`

func (s *Store) ensureSelfDeletionTables(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, selfDeletionDDL)
	return err
}

// StoreDeletionTicket records a fresh sign-in proof for the account. It
// replaces the account's earlier tickets.
func (s *Store) StoreDeletionTicket(ctx context.Context, ticketHash, accountID string, expiresAt, now time.Time) error {
	if ticketHash == "" || accountID == "" {
		return errors.New("deletion ticket: hash and account required")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := execAll(ctx, tx, []accountStatement{
		{`DELETE FROM account_deletion_tickets WHERE expires_at <= ? OR account_id = ?`, []any{now.Unix(), accountID}},
		{`INSERT INTO account_deletion_tickets(ticket_hash, account_id, expires_at) VALUES(?, ?, ?)`, []any{ticketHash, accountID, expiresAt.Unix()}},
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// CheckDeletionTicket reports whether the ticket is live, without spending it.
func (s *Store) CheckDeletionTicket(ctx context.Context, ticketHash, accountID string, now time.Time) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM account_deletion_tickets WHERE `+deletionTicketLive, ticketHash, accountID, now.Unix()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.ErrDeletionTicketInvalid
	}
	return err
}

func spendDeletionTicketTx(ctx context.Context, tx *immediateTx, ticketHash, accountID string, now time.Time) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM account_deletion_tickets WHERE `+deletionTicketLive, ticketHash, accountID, now.Unix())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return storage.ErrDeletionTicketInvalid
	}
	return nil
}

// ConsumeEmailCode checks a mailed code and spends it, without signing anyone
// in. Wrong codes count toward the code's attempt limit.
func (s *Store) ConsumeEmailCode(ctx context.Context, codeID, canonicalEmail string, codeHash []byte, now time.Time) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := consumeEmailCodeTx(ctx, tx, codeID, canonicalEmail, codeHash, now.UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// ApplySignInHold takes the free daily quota from an account that was opened
// with the sign-in of a recently deleted one, until the hold ends. It reports
// whether a hold applies. An account that existed before the deletion is left
// alone: two accounts may share an email address. Safe to call on every
// sign-in.
func (s *Store) ApplySignInHold(ctx context.Context, signInHashes []string, accountID string, now time.Time) (bool, error) {
	var heldAt, expiresAt int64
	for _, hash := range signInHashes {
		var held, expires int64
		err := s.db.QueryRowContext(ctx, `SELECT held_at, expires_at FROM deleted_sign_in_holds WHERE sign_in_hash = ? AND expires_at > ?`, hash, now.Unix()).Scan(&held, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if expires > expiresAt {
			heldAt, expiresAt = held, expires
		}
	}
	if expiresAt == 0 {
		return false, nil
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var created string
	if err := tx.QueryRowContext(ctx, `SELECT created_at FROM accounts WHERE account_id = ?`, accountID).Scan(&created); err != nil {
		return false, err
	}
	// created_at is read before a sign-in waits for the write lock, so an
	// account opened during the deletion can look slightly older than it.
	if decodeTime(created).Unix() < heldAt-int64(signInHoldMargin/time.Second) {
		return false, nil
	}
	if err := execAll(ctx, tx, []accountStatement{
		{`INSERT INTO sign_in_hold_accounts(account_id, expires_at, restore_quota)
			SELECT account_id, ?, quota_class = 'default' FROM accounts WHERE account_id = ?
			ON CONFLICT(account_id) DO UPDATE SET expires_at = max(expires_at, excluded.expires_at),
				restore_quota = max(restore_quota, excluded.restore_quota)`, []any{expiresAt, accountID}},
		{`UPDATE accounts SET quota_class = 'prepaid' WHERE account_id = ? AND quota_class = 'default'`, []any{accountID}},
	}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// SignInHoldActive reports whether the account was opened with the sign-in of
// a recently deleted one.
func (s *Store) SignInHoldActive(ctx context.Context, accountID string, now time.Time) (bool, error) {
	var held bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sign_in_hold_accounts WHERE account_id = ? AND expires_at > ?)`, accountID, now.Unix()).Scan(&held)
	return held, err
}

// ExpireSignInHolds ends finished holds and gives the accounts opened
// meanwhile their normal free quota.
func (s *Store) ExpireSignInHolds(ctx context.Context, now time.Time) error {
	unix := now.Unix()
	var due bool
	if err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM deleted_sign_in_holds WHERE expires_at <= ?1)
			OR EXISTS (SELECT 1 FROM sign_in_hold_accounts WHERE expires_at <= ?1)`, unix).Scan(&due); err != nil || !due {
		return err
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := execAll(ctx, tx, []accountStatement{
		{`UPDATE accounts SET quota_class = 'default' WHERE quota_class = 'prepaid'
			AND account_id IN (SELECT account_id FROM sign_in_hold_accounts WHERE expires_at <= ? AND restore_quota = 1)`, []any{unix}},
		{`DELETE FROM sign_in_hold_accounts WHERE expires_at <= ?`, []any{unix}},
		{`DELETE FROM deleted_sign_in_holds WHERE expires_at <= ?`, []any{unix}},
	}); err != nil {
		return err
	}
	return tx.Commit()
}
