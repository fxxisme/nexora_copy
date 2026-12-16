package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zoreAI/nexora/internal/app"
)

func TestMigrateStructuredAndLegacySQLiteToPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint("legacy=", legacy), func(t *testing.T) {
			schema := fmt.Sprintf("nexora_migrate_test_%d", time.Now().UnixNano())
			if _, err := db.Exec("CREATE SCHEMA " + schema); err != nil {
				t.Fatal(err)
			}
			defer db.Exec("DROP SCHEMA " + schema + " CASCADE")
			parsed, _ := url.Parse(dsn)
			params := parsed.Query()
			params.Set("search_path", schema)
			parsed.RawQuery = params.Encode()
			destination := parsed.String()
			t.Setenv("DATABASE_URL", destination)
			t.Setenv("STORAGE_BACKEND", "postgres")
			dir := t.TempDir()
			source := app.NewStore(dir)
			email, secret := "person@example.com", "saved-secret"
			account := app.Account{AccessToken: "account", Email: &email, MFASecret: &secret, MFAStatus: "enabled", RegistrationCompleted: true, Quota: 4, ImageQuotaUnknown: true}
			if err := source.SaveAccounts([]app.Account{account}); err != nil {
				t.Fatal(err)
			}
			tasks := []app.ImageTask{{ID: "task", OwnerID: "owner", Status: "running", ChargedCount: 1, Data: []map[string]any{{"url": "/images/result.png"}}}}
			if err := source.SaveTasks(tasks); err != nil {
				t.Fatal(err)
			}
			if legacy {
				if err := source.SaveDocument("image_tasks.json", tasks); err != nil {
					t.Fatal(err)
				}
			}
			if err := source.Close(); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "chatgpt2api.db")
			if legacy {
				raw, err := sql.Open("sqlite", file)
				if err != nil {
					t.Fatal(err)
				}
				for _, table := range []string{"app_image_account_leases", "app_account_records", "app_image_tasks", "app_image_task_owners"} {
					if _, err := raw.Exec("DROP TABLE " + table); err != nil {
						t.Fatal(err)
					}
				}
				payload, _ := json.Marshal(account)
				if _, err := raw.Exec("INSERT INTO app_accounts VALUES (?,0,?)", fmt.Sprintf("%x", []byte("legacy-key")), string(payload)); err != nil {
					t.Fatal(err)
				}
				if _, err := raw.Exec("DELETE FROM app_migrations WHERE name IN ('account_columns_v2','image_task_rows_v2')"); err != nil {
					t.Fatal(err)
				}
				raw.Close()
			}
			if err := migrate(file, destination); err != nil {
				t.Fatal(err)
			}
			result, err := app.OpenStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer result.Close()
			accounts := result.LoadAccounts()
			if len(accounts) != 1 || accounts[0].ID < 1 || accounts[0].MFASecret == nil || *accounts[0].MFASecret != secret || !accounts[0].RegistrationCompleted || !accounts[0].ImageQuotaUnknown {
				t.Fatal("migration lost account identity, credentials or booleans")
			}
			gotTasks := result.LoadTasks()
			if len(gotTasks) != 1 || gotTasks[0].ChargedCount != 1 || gotTasks[0].OwnerID != "owner" || gotTasks[0].Data[0]["url"] != "/images/result.png" {
				t.Fatal("migration lost task ownership or charge")
			}
			if err := result.UpdateAccounts(func(items []app.Account) []app.Account { return append(items, app.Account{AccessToken: "second"}) }); err != nil {
				t.Fatalf("account sequence was not restored: %v", err)
			}
		})
	}
}
