package state

import (
	"context"
	"database/sql"
)

type Relay struct{ Gateway, Instance, Name, Alias, URL string }

// Replace only an authenticated gateway's snapshot. A failed probe never calls this.
func (s *Store) SyncRelays(ctx context.Context, gateway string, items []Relay) error {
	if len(items) == 0 {
		return s.ClearRelays(ctx, gateway)
	}
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM discovered_relays WHERE gateway=?", gateway); err != nil {
			return err
		}
		for _, v := range items {
			if _, err := tx.ExecContext(ctx, "INSERT INTO discovered_relays VALUES(?,?,?,?,?,?)", gateway, v.Instance, v.Name, v.Alias, v.URL, s.now().UnixNano()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) ClearRelays(ctx context.Context, gateway string) error {
	return s.exec(ctx, "DELETE FROM discovered_relays WHERE gateway=?", gateway)
}

func (s *Store) Relays(ctx context.Context) ([]Relay, error) {
	rows, err := s.pool.ReadDB().QueryContext(ctx, `SELECT gateway,gateway_instance,relay_name,alias,d.url
 FROM discovered_relays d JOIN servers s ON d.gateway=s.server_name AND d.gateway_instance=s.instance_id
 AND d.url=s.url||'/v1/relays/'||d.relay_name ORDER BY d.rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Relay
	for rows.Next() {
		var v Relay
		if err = rows.Scan(&v.Gateway, &v.Instance, &v.Name, &v.Alias, &v.URL); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) SetRelayAlias(ctx context.Context, v Relay) error {
	return s.exec(ctx, "UPDATE discovered_relays SET alias=? WHERE gateway=? AND gateway_instance=? AND relay_name=?", v.Alias, v.Gateway, v.Instance, v.Name)
}
