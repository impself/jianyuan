package app

import (
	"context"

	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
)

type SettingsService struct {
	db    *store.DB
	vault *secrets.Vault
}

func NewSettingsService(db *store.DB, vault *secrets.Vault) *SettingsService {
	return &SettingsService{db: db, vault: vault}
}

func (s *SettingsService) SaveProviderKey(provider, apiKey string) error {
	return s.vault.Set(provider, apiKey)
}

func (s *SettingsService) ListProviders() ([]string, error) { return s.vault.Providers() }

type ModelUsage struct {
	Provider, Model                                string
	Calls, InputTokens, CachedTokens, OutputTokens int64
	EstimatedUSD                                   float64
}

func (s *SettingsService) GetUsageSummary(ctx context.Context) ([]ModelUsage, error) {
	rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT provider, model, COUNT(*), SUM(input_tokens),
		SUM(cached_tokens), SUM(output_tokens), SUM(est_cost_usd)
		FROM model_calls WHERE state = 'settled' GROUP BY provider, model ORDER BY provider, model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	usage := []ModelUsage{}
	for rows.Next() {
		var u ModelUsage
		if err := rows.Scan(&u.Provider, &u.Model, &u.Calls, &u.InputTokens, &u.CachedTokens, &u.OutputTokens, &u.EstimatedUSD); err != nil {
			return nil, err
		}
		usage = append(usage, u)
	}
	return usage, rows.Err()
}
