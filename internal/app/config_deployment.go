package app

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/joho/godotenv"
)

const adminAuthEnv = "CHATGPT2API_AUTH_KEY"

func isDeploymentConfigKey(key string) bool {
	key = strings.ToUpper(strings.TrimSpace(key))
	switch key {
	case "AUTH-KEY", "DATABASE_URL", "STORAGE_BACKEND", "PROMPT_LIBRARY_REGISTRY_URL":
		return true
	default:
		return strings.HasPrefix(key, "CHATGPT2API_")
	}
}

func readDeploymentAuthKey(root string) (string, error) {
	if key := strings.TrimSpace(os.Getenv(adminAuthEnv)); key != "" {
		return key, nil
	}
	env, err := godotenv.Read(filepath.Join(root, ".env"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read deployment .env: %w", err)
	}
	return strings.TrimSpace(env[adminAuthEnv]), nil
}

func isRemovedSetting(key string) bool {
	switch key {
	case "image_retention_days", "cleanup_protect_gallery", "cleanup_protect_user_images":
		return true
	}
	return false
}

func prepareDeploymentConfig(root string, cfg *Config) error {
	imageStorageMigrated := migrateLegacyImageStorageConfig(cfg.Extra)
	if cfg.AuthKey == "" {
		legacy, _ := cfg.Extra["auth-key"].(string)
		legacy = strings.TrimSpace(legacy)
		if legacy == "" {
			return fmt.Errorf("%s 未设置，请在 .env 或启动环境中配置管理员密钥", adminAuthEnv)
		}
		if err := migrateLegacyAuthKey(root, legacy); err != nil {
			return fmt.Errorf("迁移旧管理员密钥到 .env 失败，原 config.json 已保留: %w", err)
		}
		cfg.AuthKey = legacy
		log.Printf("Nexora migrated legacy administrator key to .env")
	}

	cleaned := make(map[string]any, len(cfg.Extra))
	changed := imageStorageMigrated
	for key, value := range cfg.Extra {
		if isDeploymentConfigKey(key) || isRemovedSetting(key) {
			changed = true
			continue
		}
		cleaned[key] = value
	}
	cfg.Extra = cleaned
	if changed {
		// Authentication already has a durable deployment source. A read-only
		// legacy config must not prevent startup; the fields are ignored in
		// memory and will also be excluded from all subsequent settings saves.
		if err := writeBusinessConfig(filepath.Join(root, "config.json"), cleaned); err != nil {
			log.Printf("Nexora could not remove obsolete fields from config.json: %v", err)
		}
	}
	return nil
}

// Older Nexora releases stored WebDAV settings as top-level keys. Convert
// them before settings are exposed or saved so an upgrade keeps using the
// configured remote store.
func migrateLegacyImageStorageConfig(extra map[string]any) bool {
	if extra == nil {
		return false
	}
	if _, exists := extra["image_storage"]; exists {
		return false
	}
	legacyKeys := []string{
		"image_storage_mode", "webdav_url", "webdav_username", "webdav_password",
		"webdav_root_path", "image_storage_public_base_url",
	}
	found := false
	for _, key := range legacyKeys {
		if _, exists := extra[key]; exists {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(strAny(extra["image_storage_mode"], "local")))
	if mode == "" {
		mode = "local"
	}
	extra["image_storage"] = map[string]any{
		"enabled":         mode != "local",
		"mode":            mode,
		"webdav_url":      strAny(extra["webdav_url"], ""),
		"webdav_username": strAny(extra["webdav_username"], ""),
		"webdav_password": strAny(extra["webdav_password"], ""),
		"webdav_root_path": strAny(extra["webdav_root_path"], "chatgpt2api/images"),
		// The old field is already a public prefix, matching public_base_url.
		"public_base_url": strAny(extra["image_storage_public_base_url"], ""),
	}
	for _, key := range legacyKeys {
		delete(extra, key)
	}
	return true
}

func migrateLegacyAuthKey(root, key string) error {
	envPath, err := configWritePath(filepath.Join(root, ".env"))
	if err != nil {
		return err
	}
	content, err := os.ReadFile(envPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(content) > 0 && content[len(content)-1] != '\n' {
		content = append(content, '\n')
	}
	escaped := strings.NewReplacer(
		"\\", "\\\\", "\n", "\\n", "\r", "\\r", `"`, `\"`,
		"$", `\$`, "`", "\\`", "!", "\\!",
	).Replace(key)
	content = append(content, []byte("\n# Migrated once from legacy config.json\n"+adminAuthEnv+`="`+escaped+"\"\n")...)

	file, err := os.CreateTemp(filepath.Dir(envPath), ".nexora-env-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(content); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), envPath)
}

func writeBusinessConfig(path string, value any) error {
	target, err := configWritePath(path)
	if err != nil {
		return err
	}
	return writeJSONFile(target, value)
}

// Resolve links before an atomic rename so container config links keep pointing
// into the persistent data volume, including when the target file is new.
func configWritePath(path string) (string, error) {
	for range 16 {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return path, nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			path = target
		} else {
			path = filepath.Join(filepath.Dir(path), target)
		}
	}
	return "", errors.New("too many configuration symlinks")
}
