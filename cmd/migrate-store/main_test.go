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
			if !legacy {
				raw, err := sql.Open("sqlite", file)
				if err != nil {
					t.Fatal(err)
				}
				for _, query := range []string{
					`CREATE TABLE app_account_email_archive AS SELECT * FROM app_account_records`,
					`INSERT INTO app_import_progress(id,updated,done,payload) VALUES ('orphan',1,FALSE,'{}'),('old',1,TRUE,'{}')`,
					`INSERT INTO app_image_index(rel,size,created_at,webdav,r2,r2_key,r2_thumbnail_key,listed,owner_id,is_edit) VALUES('missing.png',1,'',0,0,'','',0,'owner',1)`,
					`INSERT INTO app_image_sync_jobs(rel,target,attempts,next_at) VALUES('missing.png','fixture',1,0)`,
				} {
					if _, err := raw.Exec(query); err != nil {
						t.Fatal(err)
					}
				}
				raw.Close()
			}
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
			t.Setenv("DATABASE_URL", "sqlite://"+filepath.Join(t.TempDir(), "other.db"))
			if err := migrate(file, destination); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DATABASE_URL", destination)
			if !legacy {
				var matched int
				if err := db.QueryRow(`SELECT COUNT(*) FROM ` + schema + `.app_import_progress`).Scan(&matched); err != nil || matched != 0 {
					t.Fatalf("copied temporary import progress: rows=%d error=%v", matched, err)
				}
				if err := db.QueryRow(`SELECT COUNT(*) FROM `+schema+`.app_account_email_archive WHERE email=$1 AND registration_completed=TRUE`, email).Scan(&matched); err != nil || matched != 1 {
					t.Fatalf("archive migration: rows=%d error=%v", matched, err)
				}
				if err := db.QueryRow(`SELECT COUNT(*) FROM ` + schema + `.app_image_index i JOIN ` + schema + `.app_image_sync_jobs j USING(rel) WHERE i.listed=FALSE AND i.owner_id='owner' AND i.is_edit=TRUE AND j.attempts=1`).Scan(&matched); err != nil || matched != 1 {
					t.Fatalf("catalog migration: rows=%d error=%v", matched, err)
				}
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
