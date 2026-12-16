package app

func (s *Store) resolveAccount(a Account) (Account, bool, error) {
	if a.ID > 0 {
		return s.AccountByID(a.ID)
	}
	if email := accountEmailKey(a.Email); email != "" {
		return s.AccountByEmail(email)
	}
	return Account{}, false, errImportChanged
}

func (s *Store) updateObservedAccount(a Account, mutate func([]Account) []Account) error {
	return s.updateObservedAccountForJob(a, mutate, "")
}

func (s *Store) updateObservedAccountForJob(a Account, mutate func([]Account) []Account, importID string) error {
	if a.ID > 0 {
		return s.updateAccountRecord("id", a.ID, mutate, importID)
	}
	if importID != "" {
		return errImportChanged
	}
	if email := accountEmailKey(a.Email); email != "" {
		return s.UpdateAccountByEmail(email, mutate)
	}
	return errImportChanged
}
