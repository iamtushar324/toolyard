package upstreams

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/guidance"
)

// Guidance: what an administrator tells agents about a server and its tools
// (internal/guidance). It lives in upstream_servers.guidance_json, and, like
// the description, it is no part of the connection: changing it never
// reconnects the server, and the gateway gets it whenever a server is
// connected, changed here or changed on another replica.

// decodeGuidance reads one guidance_json value; a bad or empty one is none.
func decodeGuidance(raw string) *guidance.Set {
	var set guidance.Set
	if raw == "" || raw == "null" || json.Unmarshal([]byte(raw), &set) != nil || set.Validate() != nil {
		return nil
	}
	if set = set.Normalized(); set.IsZero() {
		return nil
	}
	return &set
}

// SetGuidance replaces the named server's guidance; an empty set clears it.
// It returns what was stored (nil when cleared).
func (s *Service) SetGuidance(ctx context.Context, name string, set guidance.Set) (*guidance.Set, error) {
	if err := set.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	set = set.Normalized()
	var stored any
	var out *guidance.Set
	if !set.IsZero() {
		raw, err := json.Marshal(set)
		if err != nil {
			return nil, err
		}
		stored, out = string(raw), &set
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, `UPDATE upstream_servers SET guidance_json = ?, updated_at = ? WHERE name = ?`,
		stored, time.Now().UnixMilli(), name)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, ErrNotFound
	}
	if s.gw != nil {
		s.gw.SetServerGuidance(name, out)
	}
	op := opSync
	if isReservedBuiltin(name) {
		op = opGuidance
	}
	s.publish(op, name, "")
	return out, nil
}
