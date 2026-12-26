package postgres

// NewTestActivityRepository creates a repository backed by a caller-managed
// pgx.Tx (each repository operation runs inside a nested savepoint with
// transaction-local tenant context). Exported for postgres_test integration tests.
var NewTestActivityRepository = newActivityRepositoryFromTx
