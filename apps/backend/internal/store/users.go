package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// EnsureBootstrapUser creates the initial owner account if no users exist yet.
func (s *Store) EnsureBootstrapUser(ctx context.Context, username, passwordHash string) (bool, error) {
	n, err := s.CountUsers(ctx)
	if err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	id := uuid.NewString()
	now := formatTime(time.Now())
	_, err = s.writer.ExecContext(ctx,
		`INSERT INTO users(id, username, password_hash, created_at) VALUES(?, ?, ?, ?)`,
		id, username, passwordHash, now,
	)
	if err != nil {
		return false, fmt.Errorf("insert bootstrap user: %w", err)
	}
	return true, nil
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

// PruneExpiredSessions deletes all expired sessions.
func (s *Store) PruneExpiredSessions(ctx context.Context) error {
	_, err := s.writer.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, formatTime(time.Now()))
	return err
}
