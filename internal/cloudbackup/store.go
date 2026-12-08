package cloudbackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/loppo-llc/kojo/internal/store"
	"github.com/loppo-llc/kojo/internal/store/secretcrypto"
)

const (
	kvNamespace = "cloudbackup"

	kvKeyConfig = "config"
	kvKeyState  = "state"

	kvKeyS3AccessKeyID     = "secret:s3_access_key_id"
	kvKeyS3SecretAccessKey = "secret:s3_secret_access_key"
	kvKeyResticPassword    = "secret:restic_password"
)

func secretAAD(key string) []byte {
	return []byte(kvNamespace + "/" + key)
}

// LoadConfig reads the cloud backup configuration from KV, returning
// DefaultConfig when no configuration has been saved yet.
func LoadConfig(ctx context.Context, st *store.Store) (Config, error) {
	if st == nil {
		return DefaultConfig(), errors.New("cloudbackup: nil store")
	}
	rec, err := st.GetKV(ctx, kvNamespace, kvKeyConfig)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return DefaultConfig(), nil
		}
		return DefaultConfig(), fmt.Errorf("cloudbackup: load config: %w", err)
	}
	cfg := DefaultConfig()
	if err := json.Unmarshal([]byte(rec.Value), &cfg); err != nil {
		return DefaultConfig(), fmt.Errorf("cloudbackup: decode config: %w", err)
	}
	return cfg, nil
}

// SaveConfig validates and stores non-secret cloud backup config in machine-scope KV.
func SaveConfig(ctx context.Context, st *store.Store, cfg Config) error {
	if st == nil {
		return errors.New("cloudbackup: nil store")
	}
	cfg.Repo = strings.TrimSpace(cfg.Repo)
	cfg.S3Region = strings.TrimSpace(cfg.S3Region)
	if err := cfg.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("cloudbackup: encode config: %w", err)
	}
	_, err = st.PutKV(ctx, &store.KVRecord{
		Namespace: kvNamespace,
		Key:       kvKeyConfig,
		Value:     string(raw),
		Type:      store.KVTypeJSON,
		Secret:    false,
		Scope:     store.KVScopeMachine,
	}, store.KVPutOptions{})
	if err != nil {
		return fmt.Errorf("cloudbackup: save config: %w", err)
	}
	return nil
}

// LoadState reads persisted backup execution state from KV.
func LoadState(ctx context.Context, st *store.Store) (State, error) {
	if st == nil {
		return State{}, errors.New("cloudbackup: nil store")
	}
	rec, err := st.GetKV(ctx, kvNamespace, kvKeyState)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return State{}, nil
		}
		return State{}, fmt.Errorf("cloudbackup: load state: %w", err)
	}
	var stVal State
	if err := json.Unmarshal([]byte(rec.Value), &stVal); err != nil {
		return State{}, fmt.Errorf("cloudbackup: decode state: %w", err)
	}
	return stVal, nil
}

// SaveState persists backup execution state in machine-scope KV.
func SaveState(ctx context.Context, st *store.Store, stVal State) error {
	if st == nil {
		return errors.New("cloudbackup: nil store")
	}
	raw, err := json.Marshal(stVal)
	if err != nil {
		return fmt.Errorf("cloudbackup: encode state: %w", err)
	}
	_, err = st.PutKV(ctx, &store.KVRecord{
		Namespace: kvNamespace,
		Key:       kvKeyState,
		Value:     string(raw),
		Type:      store.KVTypeJSON,
		Secret:    false,
		Scope:     store.KVScopeMachine,
	}, store.KVPutOptions{})
	if err != nil {
		return fmt.Errorf("cloudbackup: save state: %w", err)
	}
	return nil
}

// LoadSecrets decrypts the configured backup secrets from KV using kek.
// Missing keys are returned as empty strings without error.
func LoadSecrets(ctx context.Context, st *store.Store, kek []byte) (Secrets, error) {
	if st == nil {
		return Secrets{}, errors.New("cloudbackup: nil store")
	}
	if len(kek) != secretcrypto.KEKSize {
		return Secrets{}, fmt.Errorf("cloudbackup: invalid KEK length %d", len(kek))
	}
	var out Secrets
	var err error
	if out.S3AccessKeyID, err = loadSecretKey(ctx, st, kek, kvKeyS3AccessKeyID); err != nil {
		return Secrets{}, err
	}
	if out.S3SecretAccessKey, err = loadSecretKey(ctx, st, kek, kvKeyS3SecretAccessKey); err != nil {
		return Secrets{}, err
	}
	if out.ResticPassword, err = loadSecretKey(ctx, st, kek, kvKeyResticPassword); err != nil {
		return Secrets{}, err
	}
	return out, nil
}

// SecretPresence reports which secret rows currently exist in KV without decrypting them.
func SecretPresence(ctx context.Context, st *store.Store) (hasAccess, hasSecret, hasPassword bool, err error) {
	if st == nil {
		return false, false, false, errors.New("cloudbackup: nil store")
	}
	if hasAccess, err = hasSecretKey(ctx, st, kvKeyS3AccessKeyID); err != nil {
		return false, false, false, err
	}
	if hasSecret, err = hasSecretKey(ctx, st, kvKeyS3SecretAccessKey); err != nil {
		return false, false, false, err
	}
	if hasPassword, err = hasSecretKey(ctx, st, kvKeyResticPassword); err != nil {
		return false, false, false, err
	}
	return hasAccess, hasSecret, hasPassword, nil
}

// SaveSecretUpdates seals and stores any non-empty, non-placeholder secret values.
func SaveSecretUpdates(ctx context.Context, st *store.Store, kek []byte, req UpdateRequest) error {
	if st == nil {
		return errors.New("cloudbackup: nil store")
	}
	updates := []struct {
		key string
		val *string
	}{
		{kvKeyS3AccessKeyID, req.S3AccessKeyID},
		{kvKeyS3SecretAccessKey, req.S3SecretAccessKey},
		{kvKeyResticPassword, req.ResticPassword},
	}
	needKEK := false
	for _, u := range updates {
		if shouldUpdateSecret(u.val) {
			needKEK = true
			break
		}
	}
	if !needKEK {
		return nil
	}
	if len(kek) != secretcrypto.KEKSize {
		return fmt.Errorf("cloudbackup: cannot save secrets without valid KEK (len=%d)", len(kek))
	}
	for _, u := range updates {
		if !shouldUpdateSecret(u.val) {
			continue
		}
		if err := saveSecretKey(ctx, st, kek, u.key, *u.val); err != nil {
			return err
		}
	}
	return nil
}

func shouldUpdateSecret(v *string) bool {
	if v == nil {
		return false
	}
	if *v == "" || *v == MaskPlaceholder {
		return false
	}
	return true
}

func hasSecretKey(ctx context.Context, st *store.Store, key string) (bool, error) {
	rec, err := st.GetKV(ctx, kvNamespace, key)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("cloudbackup: check secret %s: %w", key, err)
	}
	return rec.Secret && len(rec.ValueEncrypted) > 0, nil
}

func loadSecretKey(ctx context.Context, st *store.Store, kek []byte, key string) (string, error) {
	rec, err := st.GetKV(ctx, kvNamespace, key)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", fmt.Errorf("cloudbackup: load secret %s: %w", key, err)
	}
	if !rec.Secret || len(rec.ValueEncrypted) == 0 {
		return "", fmt.Errorf("cloudbackup: secret %s is not envelope-encrypted", key)
	}
	plain, err := secretcrypto.Open(kek, rec.ValueEncrypted, secretAAD(key))
	if err != nil {
		return "", fmt.Errorf("cloudbackup: decrypt secret %s: %w", key, err)
	}
	return string(plain), nil
}

func saveSecretKey(ctx context.Context, st *store.Store, kek []byte, key, value string) error {
	if strings.ContainsAny(value, "\x00") {
		return fmt.Errorf("cloudbackup: secret %s contains NUL byte", key)
	}
	sealed, err := secretcrypto.Seal(kek, []byte(value), secretAAD(key))
	if err != nil {
		return fmt.Errorf("cloudbackup: seal secret %s: %w", key, err)
	}
	_, err = st.PutKV(ctx, &store.KVRecord{
		Namespace:      kvNamespace,
		Key:            key,
		ValueEncrypted: sealed,
		Type:           store.KVTypeBinary,
		Secret:         true,
		Scope:          store.KVScopeMachine,
	}, store.KVPutOptions{})
	if err != nil {
		return fmt.Errorf("cloudbackup: save secret %s: %w", key, err)
	}
	return nil
}
