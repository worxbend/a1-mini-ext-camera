package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	CreatedAt    time.Time `json:"created_at"`
}

// CountUsers returns the number of registered owner accounts.
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// EnsureBootstrapUser atomically creates the initial owner account if no users exist yet.
func (s *Store) EnsureBootstrapUser(ctx context.Context, username, passwordHash string) (bool, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin bootstrap user tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return false, fmt.Errorf("count users: %w", err)
	}
	if n > 0 {
		return false, nil
	}

	id := uuid.NewString()
	now := formatTime(time.Now())
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO users(id, username, password_hash, created_at) VALUES(?, ?, ?, ?)`,
		id, username, passwordHash, now,
	); err != nil {
		return false, fmt.Errorf("insert bootstrap user: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit bootstrap user: %w", err)
	}
	return true, nil
}

// GetUserByID fetches a user by ID.
func (s *Store) GetUserByID(ctx context.Context, id string) (User, error) {
	var u User
	var created string
	err := s.reader.QueryRowContext(ctx,
		`SELECT id, username, password_hash, created_at FROM users WHERE id = ?`,
		id,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.CreatedAt = parseTime(created)
	return u, nil
}

// GetUserByUsername fetches a user by username.
func (s *Store) GetUserByUsername(ctx context.Context, username string) (User, error) {
	var u User
	var created string
	err := s.reader.QueryRowContext(ctx,
		`SELECT id, username, password_hash, created_at FROM users WHERE username = ?`,
		username,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.CreatedAt = parseTime(created)
	return u, nil
}

// UpdateUserPassword atomically updates a user's password hash and revokes all other sessions for that user.
func (s *Store) UpdateUserPassword(ctx context.Context, userID, newPasswordHash, keepSessionHash string) error {
	if strings.TrimSpace(newPasswordHash) == "" {
		return errors.New("newPasswordHash is required")
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update password tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, newPasswordHash, userID)
	if err != nil {
		return fmt.Errorf("update user password: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}

	if keepSessionHash == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`, userID, keepSessionHash)
	}
	if err != nil {
		return fmt.Errorf("revoke sessions on password update: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit password update: %w", err)
	}
	return nil
}

// RotateUserPassword atomically verifies expectedPrevHash, updates the user's password hash,
// revokes all existing sessions for userID, and inserts the new rotated session inside a single writer tx.
// Returns ErrNotFound if userID does not exist, or ErrConflict if expectedPrevHash does not match.
func (s *Store) RotateUserPassword(ctx context.Context, userID, expectedPrevHash, newPasswordHash, newSessionHash string, newSessionExpiresAt time.Time) error {
	if strings.TrimSpace(newPasswordHash) == "" {
		return errors.New("newPasswordHash is required")
	}
	if newSessionHash == "" {
		return errors.New("newSessionHash is required")
	}
	if newSessionExpiresAt.IsZero() || !newSessionExpiresAt.After(time.Now().UTC()) {
		return errors.New("newSessionExpiresAt must be in the future")
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin rotate password tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = ? WHERE id = ? AND password_hash = ?`,
		newPasswordHash, userID, expectedPrevHash,
	)
	if err != nil {
		return fmt.Errorf("rotate user password: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, userID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("check user existence: %w", err)
		}
		return ErrConflict
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("revoke sessions on password rotate: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sessions(token_hash, user_id, expires_at, created_at) VALUES(?, ?, ?, ?)`,
		newSessionHash, userID, formatTime(newSessionExpiresAt), formatTime(time.Now()),
	); err != nil {
		return fmt.Errorf("insert rotated session: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit password rotate: %w", err)
	}
	return nil
}

// CreateSession stores a hashed browser session token.
func (s *Store) CreateSession(ctx context.Context, tokenHash, userID string, expiresAt time.Time) error {
	_, err := s.writer.ExecContext(ctx,
		`INSERT INTO sessions(token_hash, user_id, expires_at, created_at) VALUES(?, ?, ?, ?)`,
		tokenHash, userID, formatTime(expiresAt), formatTime(time.Now()),
	)
	return err
}

// GetSessionUser resolves an active (unexpired) session token hash to its User.
func (s *Store) GetSessionUser(ctx context.Context, tokenHash string) (User, error) {
	var u User
	var created, expires string
	err := s.reader.QueryRowContext(ctx, `
		SELECT u.id, u.username, u.password_hash, u.created_at, s.expires_at
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ?
	`, tokenHash).Scan(&u.ID, &u.Username, &u.PasswordHash, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	if time.Now().UTC().After(parseTime(expires)) {
		_ = s.DeleteSession(ctx, tokenHash)
		return User{}, ErrNotFound
	}
	u.CreatedAt = parseTime(created)
	return u, nil
}

// DeleteSession revokes a single browser session.
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.writer.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteUserSessions revokes all sessions for userID, optionally retaining exceptTokenHash.
func (s *Store) DeleteUserSessions(ctx context.Context, userID, exceptTokenHash string) error {
	if exceptTokenHash == "" {
		_, err := s.writer.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
		return err
	}
	_, err := s.writer.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`, userID, exceptTokenHash)
	return err
}

// PruneExpiredSessions deletes all expired sessions.
func (s *Store) PruneExpiredSessions(ctx context.Context) error {
	_, err := s.writer.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, formatTime(time.Now()))
	return err
}
