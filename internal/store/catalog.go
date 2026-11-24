package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Store) ModelCatalog(ctx context.Context, cwd, agent string) (protocol.ModelCatalog, bool, error) {
	var entry protocol.ModelCatalog
	var data []byte
	err := s.db.QueryRowContext(ctx, "SELECT catalog_json FROM model_catalogs WHERE cwd = ? AND agent = ?", cwd, agent).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return entry, false, nil
	}
	if err != nil {
		return entry, false, err
	}
	err = json.Unmarshal(data, &entry)
	return entry, err == nil, err
}

func (s *Store) SaveModelCatalog(ctx context.Context, cwd string, entry protocol.ModelCatalog) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO model_catalogs(cwd, agent, catalog_json) VALUES (?, ?, ?) ON CONFLICT(cwd, agent) DO UPDATE SET catalog_json = excluded.catalog_json", cwd, entry.Agent, string(data))
	return err
}
