package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"yuanjian/internal/secrets"
	"yuanjian/internal/store"
)

// configFileName 是模型配置文件名。它放在数据目录下，只存供应商、基址、模型与协议，不含任何密钥。
const configFileName = "settings.json"

type SettingsService struct {
	db         *store.DB
	vault      *secrets.Vault
	configPath string
}

func NewSettingsService(db *store.DB, vault *secrets.Vault, dataDir string) *SettingsService {
	return &SettingsService{db: db, vault: vault, configPath: filepath.Join(dataDir, configFileName)}
}

func (s *SettingsService) SaveProviderKey(provider, apiKey string) error {
	return s.vault.Set(provider, apiKey)
}

func (s *SettingsService) ListProviders() ([]string, error) { return s.vault.Providers() }

// LoadModelConfig 读取已保存的模型配置；从未保存过时返回零值。
func (s *SettingsService) LoadModelConfig() (ModelConfig, error) {
	raw, err := os.ReadFile(s.configPath)
	if errors.Is(err, os.ErrNotExist) {
		return ModelConfig{}, nil
	}
	if err != nil {
		return ModelConfig{}, fmt.Errorf("app: read %s: %w", s.configPath, err)
	}
	var config ModelConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return ModelConfig{}, fmt.Errorf("app: parse %s: %w", s.configPath, err)
	}
	return config, nil
}

// SaveModelConfig 校验并保存模型配置。配置写临时文件再改名，避免留下半截文件。
func (s *SettingsService) SaveModelConfig(config ModelConfig) error {
	if _, err := config.endpoint(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("app: encode model config: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.configPath), ".settings-*.tmp")
	if err != nil {
		return fmt.Errorf("app: create temp config: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("app: write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("app: sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("app: close temp config: %w", err)
	}
	if err := os.Rename(tmpName, s.configPath); err != nil {
		return fmt.Errorf("app: replace %s: %w", s.configPath, err)
	}
	return nil
}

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
