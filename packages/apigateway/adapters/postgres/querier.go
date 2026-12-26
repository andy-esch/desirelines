package postgres

// rowScanner is the minimal pgx.Rows subset consumed by repository scan
// helpers. Kept narrow so unit tests can supply lightweight row fakes without
// embedding nil pgx interfaces; pgx.Rows satisfies it in production.
type rowScanner interface {
	Next() bool
	Scan(dest ...interface{}) error
	Err() error
}
