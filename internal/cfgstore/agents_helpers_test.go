package cfgstore

import "database/sql"

// Store methods only the tests of this package use.

const agentCols = `id, name, description, key_hash, key_prefix, created_at, created_source, created_actor, rotated_at, last_used_at, revoked_at, request_count`

func scanAgent(r interface{ Scan(...any) error }) (Agent, error) {
	var a Agent
	err := r.Scan(&a.ID, &a.Name, &a.Description, &a.KeyHash, &a.KeyPrefix, &a.CreatedAt, &a.CreatedSource, &a.CreatedActor, &a.RotatedAt, &a.LastUsedAt, &a.RevokedAt, &a.RequestCount)
	return a, err
}

// RotateAgentKey replaces the key of an agent: the old key stops resolving.
func (s *Store) RotateAgentKey(id, hash, prefix string, at int64) error {
	return s.execOne(`UPDATE agents SET key_hash = ?, key_prefix = ?, rotated_at = ? WHERE id = ? AND revoked_at = 0`, hash, prefix, at, id)
}

// TouchAgent adds n requests and moves last_used_at forward.
func (s *Store) TouchAgent(id string, n, at int64) error {
	return s.db.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE agents SET request_count = request_count + ?, last_used_at = MAX(last_used_at, ?) WHERE id = ?`, n, at, id)
		return err
	})
}
