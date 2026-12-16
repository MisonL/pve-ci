package store

// RawExecForTest exposes raw SQL to in-package tests only (e.g. audit immutability).
func (s *Store) RawExecForTest(query string) error {
	_, err := s.db.Exec(query)
	return err
}
