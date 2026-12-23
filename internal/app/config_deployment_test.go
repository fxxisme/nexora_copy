package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joho/godotenv"
)

func TestDeploymentAuthSourcesAndLegacyMigration(t *testing.T) {
	tests := []struct {
		name    string
		process string
		file    string
		legacy  string
		want    string
		migrate bool
	}{
		{"process wins", "process-admin", "file-admin", "legacy-admin", "process-admin", false},
		{"dotenv wins", "", "file-admin", "legacy-admin", "file-admin", false},
		{"legacy migration", "", "", "legacy-admin", "legacy-admin", true},
		{"numeric key preserves zeros", "", "", "00123", "00123", true},
		{"escaped legacy key", "", "", "old-$HOME-`key`!\"\\tail\nsuffix", "old-$HOME-`key`!\"\\tail\nsuffix", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(adminAuthEnv, tt.process)
			root := t.TempDir()
			envPath := filepath.Join(root, ".env")
			original := "# deployment settings\nDATABASE_URL=sqlite:///fixture.db"
			if tt.file != "" {
				original += "\nCHATGPT2API_AUTH_KEY=" + tt.file + "\n"
			}
			if err := os.WriteFile(envPath, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			if err := writeJSONFile(filepath.Join(root, "config.json"), map[string]any{
				"auth-key": tt.legacy, "base_url": "https://images.example.test",
				"custom_business": map[string]any{"enabled": true},
			}); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadConfig(filepath.Join(root, "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := prepareDeploymentConfig(root, &cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.AuthKey != tt.want {
				t.Fatal("wrong administrator key source")
			}
			content, err := os.ReadFile(envPath)
			if err != nil {
				t.Fatal(err)
			}
			if tt.migrate {
				if !bytes.HasPrefix(content, []byte(original)) {
					t.Fatal("migration changed existing deployment settings")
				}
				values, err := godotenv.Read(envPath)
				if err != nil || values[adminAuthEnv] != tt.want {
					t.Fatal("migrated key did not round-trip")
				}
				info, err := os.Stat(envPath)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("migrated env file must have 0600 permissions")
				}
			} else if string(content) != original {
				t.Fatal("existing deployment settings were rewritten")
			}
			saved := readJSONFile(filepath.Join(root, "config.json"), map[string]any{})
			if _, exists := saved["auth-key"]; exists {
				t.Fatal("legacy key remains in business config")
			}
			if saved["base_url"] != "https://images.example.test" || saved["custom_business"] == nil {
				t.Fatal("migration lost business settings")
			}
			reloaded, err := loadConfig(filepath.Join(root, "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := prepareDeploymentConfig(root, &reloaded); err != nil {
				t.Fatal(err)
			}
			again, err := os.ReadFile(envPath)
			if err != nil || !bytes.Equal(content, again) {
				t.Fatal("repeated startup rewrote deployment settings")
			}
			if os.Getenv(adminAuthEnv) != tt.process {
				t.Fatal("migration modified the process environment")
			}
		})
	}
}

func TestLegacyMigrationFailurePreservesOriginalKey(t *testing.T) {
	t.Setenv(adminAuthEnv, "")
	root := t.TempDir()
	path := filepath.Join(root, "config.json")
	if err := writeJSONFile(path, map[string]any{"auth-key": "legacy-admin", "proxy": ""}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "missing", "env"), filepath.Join(root, ".env")); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	err = prepareDeploymentConfig(root, &cfg)
	if err == nil || strings.Contains(err.Error(), "legacy-admin") {
		t.Fatal("failed migration must return a safe error")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("failed migration discarded the original configuration")
	}
}

func TestReadOnlyLegacyCleanupKeepsDurableDeploymentAuth(t *testing.T) {
	t.Setenv(adminAuthEnv, "")
	root := t.TempDir()
	path := filepath.Join(root, "config.json")
	if err := writeJSONFile(path, map[string]any{"auth-key": "legacy-admin"}); err != nil {
		t.Fatal(err)
	}
	// Block the existing JSON writer without relying on the test user's UID.
	if err := os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareDeploymentConfig(root, &cfg); err != nil {
		t.Fatal(err)
	}
	key, err := readDeploymentAuthKey(root)
	if err != nil || key != "legacy-admin" || cfg.AuthKey != key {
		t.Fatal("legacy cleanup failure lost the migrated key")
	}
	if _, exists := cfg.Extra["auth-key"]; exists {
		t.Fatal("legacy field must be inactive in memory")
	}
}

func TestSettingsKeepDeploymentParametersOutOfJSON(t *testing.T) {
	root := t.TempDir()
	envPath := filepath.Join(root, ".env")
	original := []byte("CHATGPT2API_AUTH_KEY=admin-key\nCHATGPT2API_IMAGE_TASK_WORKERS=8\n")
	if err := os.WriteFile(envPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	s := &Server{root: root, cfg: Config{AuthKey: "admin-key", Extra: map[string]any{
		"auth-key": "old-admin", "DATABASE_URL": "deployment-only",
		"CHATGPT2API_IMAGE_TASK_WORKERS": 16, "custom_business": true,
	}}}
	request := httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"base_url":"https://images.example.test","log_retention_days":7,"image_retention_days":30,"cleanup_protect_gallery":true,"cleanup_protect_user_images":true}`))
	request.Header.Set("Authorization", "Bearer admin-key")
	response := httptest.NewRecorder()
	s.handleSettings(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("save business settings: HTTP %d", response.Code)
	}
	saved := readJSONFile(filepath.Join(root, "config.json"), map[string]any{})
	if saved["log_retention_days"] != float64(7) || s.cfg.LogRetentionDays != 7 {
		t.Fatal("shared retention was not saved")
	}
	for _, key := range []string{"image_retention_days", "cleanup_protect_gallery", "cleanup_protect_user_images"} {
		if _, exists := saved[key]; exists || strings.Contains(response.Body.String(), key) {
			t.Fatalf("obsolete setting %s was saved or returned", key)
		}
	}
	for key := range saved {
		if isDeploymentConfigKey(key) {
			t.Fatalf("deployment parameter %s was persisted", key)
		}
	}
	if saved["base_url"] != "https://images.example.test" || saved["custom_business"] != true {
		t.Fatal("business settings were not preserved")
	}
	after, err := os.ReadFile(envPath)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("saving business settings modified .env")
	}
	if bytes.Contains(response.Body.Bytes(), []byte("admin-key")) || bytes.Contains(response.Body.Bytes(), []byte("deployment-only")) {
		t.Fatal("settings response exposed deployment parameters")
	}
	encoded, err := json.Marshal(s.cfg)
	if err != nil || bytes.Contains(encoded, []byte("admin-key")) {
		t.Fatal("serializing Config exposed the administrator key")
	}
}

func TestSettingsRejectDeploymentParametersBeforeMutation(t *testing.T) {
	for _, key := range []string{"auth-key", "CHATGPT2API_AUTH_KEY", "CHATGPT2API_ADDR", "DATABASE_URL", "STORAGE_BACKEND", "CHATGPT2API_IMAGE_TASK_WORKERS"} {
		t.Run(key, func(t *testing.T) {
			root := t.TempDir()
			s := &Server{root: root, cfg: Config{AuthKey: "admin-key", BaseURL: "https://old.example.test", Extra: map[string]any{}}}
			body, _ := json.Marshal(map[string]any{key: "attempted-value", "base_url": "https://new.example.test"})
			request := httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewReader(body))
			request.Header.Set("Authorization", "Bearer admin-key")
			response := httptest.NewRecorder()
			s.handleSettings(response, request)
			if response.Code != http.StatusBadRequest || s.cfg.BaseURL != "https://old.example.test" || s.cfg.AuthKey != "admin-key" {
				t.Fatal("deployment setting was accepted or partially changed business settings")
			}
			if _, err := os.Stat(filepath.Join(root, "config.json")); !os.IsNotExist(err) {
				t.Fatal("rejected request wrote business config")
			}
			if bytes.Contains(response.Body.Bytes(), []byte("attempted-value")) {
				t.Fatal("validation error echoed a deployment value")
			}
		})
	}
}

func TestLinkedContainerConfigsSurviveRootRecreation(t *testing.T) {
	t.Setenv(adminAuthEnv, "")
	data := t.TempDir()
	if err := writeJSONFile(filepath.Join(data, "config.json"), map[string]any{
		"auth-key": "legacy-admin", "base_url": "https://images.example.test",
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		root := t.TempDir()
		for _, name := range []string{".env", "config.json"} {
			if err := os.Symlink(filepath.Join(data, name), filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := loadConfig(filepath.Join(root, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := prepareDeploymentConfig(root, &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.AuthKey != "legacy-admin" || cfg.BaseURL != "https://images.example.test" {
			t.Fatal("recreated container lost deployment or business settings")
		}
		server := &Server{root: root, cfg: cfg}
		if err := server.saveConfig(); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{".env", "config.json"} {
			info, err := os.Lstat(filepath.Join(root, name))
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("atomic save replaced the %s persistence link", name)
			}
		}
	}
}

func TestLegacyFlatWebDAVConfigMigratesThroughContainerLink(t *testing.T) {
	t.Setenv(adminAuthEnv, "fixture-admin")
	root := t.TempDir()
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, ".env"), []byte("# deployment settings\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(data, "config.json"), map[string]any{
		"image_storage_mode": "webdav",
		"webdav_url": "https://dav.example.test/remote.php/dav/files/user",
		"webdav_username": "fixture-user",
		"webdav_password": "fixture-password",
		"webdav_root_path": "nexora/images",
		"image_storage_public_base_url": "https://cdn.example.test/images",
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env", "config.json"} {
		if err := os.Symlink(filepath.Join(data, name), filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := loadConfig(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareDeploymentConfig(root, &cfg); err != nil {
		t.Fatal(err)
	}
	settings, err := parseImageStorageSettings(cfg.Extra["image_storage"])
	if err != nil || !settings.Enabled || settings.Mode != "webdav" || settings.WebDAVURL != "https://dav.example.test/remote.php/dav/files/user" ||
		settings.Username != "fixture-user" || settings.Password != "fixture-password" || settings.RootPath != "nexora/images" ||
		settings.PublicBaseURL != "https://cdn.example.test/images" {
		t.Fatalf("legacy WebDAV configuration was not preserved: %+v, err=%v", settings, err)
	}
	server := &Server{root: root, cfg: cfg}
	if got := server.imageURLForEntry("https://app.example.test", "abc.png", imageStorageEntry{WebDAV: true}); got != "https://cdn.example.test/images/abc.png" {
		t.Fatalf("legacy public prefix semantics changed: %s", got)
	}
	saved := readJSONFile(filepath.Join(data, "config.json"), map[string]any{})
	if _, exists := saved["image_storage_mode"]; exists {
		t.Fatal("legacy flat storage setting remains in persisted config")
	}
	if _, exists := saved["webdav_password"]; exists {
		t.Fatal("legacy flat password remains in persisted config")
	}
	persisted, ok := saved["image_storage"].(map[string]any)
	if !ok || persisted["enabled"] != true || persisted["mode"] != "webdav" || persisted["public_base_url"] != "https://cdn.example.test/images" {
		t.Fatalf("nested storage settings were not persisted: %#v", saved["image_storage"])
	}
	link, err := os.Lstat(filepath.Join(root, "config.json"))
	if err != nil || link.Mode()&os.ModeSymlink == 0 {
		t.Fatal("config migration replaced the persistent data link")
	}
}
