package app

import "testing"

func TestSharedTokenCannotRedirectObservedWrites(t *testing.T) {
	store := NewStore(t.TempDir())
	defer store.Close()
	a, b := "a@example.com", "b@example.com"
	input := []Account{{Email: &a, AccessToken: "shared"}, {Email: &b, AccessToken: "shared"}}
	if err := store.SaveAccounts(input); err != nil {
		t.Fatal(err)
	}
	first := store.LoadAccounts()[0]
	mutate := func(rows []Account) []Account { rows[0].Success++; return rows }
	if err := store.updateObservedAccount(Account{AccessToken: "shared"}, mutate); err == nil {
		t.Fatal("token alone authorized a write")
	}
	if err := store.updateObservedAccount(first, mutate); err != nil {
		t.Fatal(err)
	}
	if rows := store.LoadAccounts(); rows[0].Success != 1 || rows[1].Success != 0 {
		t.Fatal("write crossed account identities")
	}
	if err := store.UpdateAccountByID(first.ID, func([]Account) []Account { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAccounts(input); err != nil {
		t.Fatal(err)
	}
	if err := store.updateObservedAccount(first, mutate); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.AccountByEmail(a)
	if err != nil || !ok || got.ID == first.ID || got.Success != 0 {
		t.Fatal("stale write reached recreated account")
	}
}

func TestAccountEmailUniqueMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			dsn := ""
			if backend == "postgres" {
				dsn = postgresTestSchema(t)
			}
			dir := t.TempDir()
			s, err := openStore(dir, backend, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			exec := func(stmt string) {
				t.Helper()
				if _, err := s.db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
			exec("DELETE FROM app_migrations WHERE name='account_email_unique_v1'")
			exec("DROP INDEX app_account_email_unique_idx")
			if backend == "sqlite" {
				exec("PRAGMA foreign_keys=ON")
				exec("CREATE UNIQUE INDEX old_token_hash ON app_account_records(token_hash)")
			} else {
				exec("ALTER TABLE app_account_records ADD UNIQUE(token_hash)")
			}
			exec(`INSERT INTO app_account_records(id,ordinal,token_hash,access_token,email,status,success) VALUES
				(11,0,'a','first',' Owner@example.com ','active',2),
				(12,1,'b','second','owner@example.com','disabled',3)`)
			exec("INSERT INTO app_account_history(account_id,changed_at,previous_status,next_status,reason) VALUES(11,'now','active','abnormal','test')")
			exec("INSERT INTO app_image_account_leases(id,account_id,expires_at) VALUES('lease',11,123456)")
			for range 2 {
				if err := s.migrateStructuredAccounts(); err != nil {
					t.Fatal(err)
				}
			}
			items := s.LoadAccounts()
			if len(items) != 1 || items[0].ID != 12 || items[0].Success != 5 || items[0].ImageInflight != 1 {
				t.Fatal("incorrect account merge")
			}
			for _, table := range []string{"app_account_history", "app_image_account_leases"} {
				var id int64
				if err := s.db.QueryRow("SELECT account_id FROM " + table).Scan(&id); err != nil || id != 12 {
					t.Fatal(table, err, id)
				}
			}
			exec("INSERT INTO app_account_records(ordinal,token_hash,email) VALUES(3,'shared','other@example.com'),(4,'shared',NULL),(5,'shared',NULL)")
			if _, err := s.db.Exec("INSERT INTO app_account_records(ordinal,token_hash,email) VALUES(6,'another',' OWNER@EXAMPLE.COM ')"); err == nil {
				t.Fatal("duplicate email accepted")
			}
		})
	}
}
