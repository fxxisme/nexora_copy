package app

import (
	"database/sql"
	"fmt"
	"testing"
)

func TestAccountWriteParityAcrossBatches(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			dsn := ""
			if backend == "postgres" {
				dsn = postgresTestSchema(t)
			}
			store, err := openStore(t.TempDir(), backend, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			items := make([]Account, 101)
			for i := range items {
				email := fmt.Sprintf("row-%03d@example.com", i)
				items[i] = Account{Email: &email, AccessToken: "shared", Mailbox: map[string]any{"label": "before"}}
			}
			items[100].Status = "unexpected"
			if err := store.SaveAccounts(items); err == nil || len(store.LoadAccounts()) != 0 {
				t.Fatal("invalid last row did not roll back the first batch")
			}
			items[100].Status = AccountActive
			err = store.updateIdentitiesTx(items, func([]Account) []Account { return items }, func(tx *sql.Tx) error {
				for _, i := range []int{0, 99, 100} {
					var email string
					if err := tx.QueryRow("SELECT email FROM app_account_records WHERE id="+store.bind(1), items[i].ID).Scan(&email); err != nil || email != *items[i].Email {
						return fmt.Errorf("row %d received incorrect ID %d: %v", i, items[i].ID, err)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			change := func(rows []Account) {
				for i := range rows {
					rows[i].Mailbox["label"] = "after"
					rows[i].Status = AccountDisabled
				}
			}
			if err := store.UpdateAccountByEmail(*items[0].Email, func(rows []Account) []Account {
				change(rows)
				return rows
			}); err != nil {
				t.Fatal(err)
			}
			n, err := store.updateSelectedAccounts(t.Context(), []string{*items[99].Email, *items[100].Email}, change)
			if n != 2 || err != nil {
				t.Fatalf("batch changed %d accounts: %v", n, err)
			}
			for _, i := range []int{0, 99, 100} {
				row, found, err := store.AccountByID(items[i].ID)
				if err != nil || !found || row.Status != AccountDisabled || row.Mailbox["label"] != "after" || row.UpdatedAt == nil {
					t.Fatalf("row %d: inconsistent account update: %v", i, err)
				}
			}
		})
	}
}

func TestAccountBatchRejectsInvalidStatuses(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	for _, invalid := range []Account{
		{AccessToken: "bad", Status: "正常"},
		{AccessToken: "bad", Status: "unknown", ImportPendingStatus: AccountActive},
		{AccessToken: "bad", Status: AccountAbnormal, ImportPendingStatus: "1"},
	} {
		if err := store.SaveAccounts([]Account{{AccessToken: "ok"}, invalid}); err == nil {
			t.Fatal("saved an invalid account status")
		}
		if len(store.LoadAccounts()) != 0 {
			t.Fatal("partial batch committed")
		}
	}
}

func TestAccountStatusMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			dsn := ""
			if backend == "postgres" {
				dsn = postgresTestSchema(t)
			}
			store, err := openStore(t.TempDir(), backend, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			for _, sql := range []string{
				`DELETE FROM app_migrations WHERE name='account_status_codes_v1'`,
				`DROP INDEX app_account_text_idx`,
				`CREATE INDEX app_account_text_idx ON app_account_records(id) WHERE status='正常'`,
				`INSERT INTO app_account_records(id,ordinal,token_hash,access_token,status,import_pending_status,quota,updated_at) VALUES
				 (1,1,'a','a','正常','',7,'original'), (2,2,'b','b','限流','',0,'original'),
				 (3,3,'c','c','异常','正常',1,'original'), (4,4,'d','d','封号','',0,'original'),
				 (5,5,'e','e','禁用','',5,'original'), (6,6,'f','f','other','',5,'original')`,
				`INSERT INTO app_account_history(account_id,changed_at,previous_status,next_status,reason) VALUES(3,'past','正常','异常','test')`,
			} {
				if _, err := store.db.Exec(sql); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := store.migrateStructuredAccounts(); err != nil {
					t.Fatal(err)
				}
			}
			for i, want := range []AccountStatus{AccountActive, AccountLimited, AccountAbnormal, AccountBanned, AccountDisabled, AccountAbnormal} {
				row, found, err := store.AccountByID(int64(i + 1))
				if err != nil || !found || row.Status != want || ptrString(row.UpdatedAt) != "original" {
					t.Fatalf("row %d: status=%q found=%v err=%v", i+1, row.Status, found, err)
				}
				if (i == 0 && row.Quota != 7) || (i == 2 && row.ImportPendingStatus != AccountActive) {
					t.Fatal("migration changed quota or lost the deferred import state")
				}
			}
			var prev, next string
			if err := store.db.QueryRow("SELECT previous_status,next_status FROM app_account_history WHERE account_id=3").Scan(&prev, &next); err != nil || prev != "active" || next != "abnormal" {
				t.Fatal("incorrect history", prev, next, err)
			}
		})
	}
}
