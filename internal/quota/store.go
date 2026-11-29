package quota

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// DB runs transactions on seelegent.db; *store.Store satisfies it.
type DB interface {
	Read(ctx context.Context, fn func(*sql.Tx) error) error
	Write(ctx context.Context, fn func(*sql.Tx) error) error
}

// timeFormat is how times are stored: UTC, sortable as text.
const timeFormat = "2006-01-02T15:04:05.000000000Z"

// Store keeps the last snapshot of every account in the quota_cache table, and each account's signed-in email in
// memory only (never written to SQLite; after a daemon restart the map is empty until Refresher.Run's first good
// read fills it again).
type Store struct {
	db     DB
	mu     sync.Mutex
	emails map[string]string
}

// NewStore returns the quota cache on db.
func NewStore(db DB) *Store { return &Store{db: db, emails: map[string]string{}} }

// Get returns the snapshot of one account; found is false when it has none.
func (s *Store) Get(ctx context.Context, id string) (snap Snapshot, found bool, err error) {
	var data string
	err = s.db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT data FROM quota_cache WHERE account_id = ?", id).Scan(&data)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, false, nil
	}
	if err != nil {
		return Snapshot{}, false, fmt.Errorf("read quota of %s: %w", id, err)
	}
	snap = decodeSnapshot(id, data)
	s.mu.Lock()
	snap.Email = s.emails[id]
	s.mu.Unlock()
	return snap, true, nil
}

// All returns the snapshots of every account, by account id.
func (s *Store) All(ctx context.Context) (map[string]Snapshot, error) {
	out := map[string]Snapshot{}
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT account_id, data FROM quota_cache")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, data string
			if err := rows.Scan(&id, &data); err != nil {
				return err
			}
			out[id] = decodeSnapshot(id, data)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("read quota cache: %w", err)
	}
	s.mu.Lock()
	for id, email := range s.emails {
		if snap, ok := out[id]; ok {
			snap.Email = email
			out[id] = snap
		}
	}
	s.mu.Unlock()
	return out, nil
}

// Put stores the snapshot of its account, replacing the previous one. Email is kept in memory only (Snapshot.Email
// has json:"-") and updated only after the database write succeeds.
func (s *Store) Put(ctx context.Context, snap Snapshot, now time.Time) error {
	data, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("store quota of %s: %w", snap.AccountID, err)
	}
	err = s.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO quota_cache (account_id, data, updated_at) VALUES (?, ?, ?)
			ON CONFLICT (account_id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
			snap.AccountID, string(data), now.UTC().Format(timeFormat))
		return err
	})
	if err != nil {
		return fmt.Errorf("store quota of %s: %w", snap.AccountID, err)
	}
	s.mu.Lock()
	if snap.Email != "" {
		s.emails[snap.AccountID] = snap.Email
	} else {
		delete(s.emails, snap.AccountID)
	}
	s.mu.Unlock()
	return nil
}

// MarkNeedsLogin records that a run of account id (on backend name) was refused for its sign-in or key at now:
// the account counts as signed out (it keeps its last numbers) until a successful read, or for an API-key account
// until its key is replaced.
func (s *Store) MarkNeedsLogin(ctx context.Context, id, name, message string, now time.Time) error {
	prev, found, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if !found {
		prev = Snapshot{AccountID: id, Backend: name, Source: SourceActive, Groups: []Group{}}
	}
	if message == "" {
		message = "the sign-in was refused"
	}
	prev.Error = newError(fmt.Errorf("%w: %s", ErrNeedsLogin, message), now)
	return s.Put(ctx, prev, now)
}

// decodeSnapshot reads a stored snapshot. A row that cannot be read affects only its own account: it comes back
// as a snapshot without numbers whose error says the stored quota is unreadable, and the next good read replaces
// it. It is never silently treated as "full quota".
func decodeSnapshot(id, data string) Snapshot {
	var snap Snapshot
	if err := json.Unmarshal([]byte(data), &snap); err != nil {
		return Snapshot{AccountID: id, Source: SourceActive, Groups: []Group{},
			Error: &Error{Kind: KindFormat, Message: "the stored quota is unreadable: " + err.Error()}}
	}
	snap.AccountID = id
	return snap
}
