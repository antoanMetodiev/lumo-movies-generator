package dbx

import (
	"os"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
)

// applyPoolEnv lets DB_MAX_CONNS / DB_MIN_CONNS override the pool size set in
// Dial (unset or invalid = keep it). Added for the move to Oracle
// (2026-12-03): while the Oracle and Render copies of a service run side by
// side they share each Aiven database's 20-connection limit, so the Oracle
// copy runs with a small pool. The same file is in every service's dbx.
func applyPoolEnv(cfg *pgxpool.Config) {
	if n, err := strconv.Atoi(os.Getenv("DB_MAX_CONNS")); err == nil && n > 0 {
		cfg.MaxConns = int32(n)
	}
	if n, err := strconv.Atoi(os.Getenv("DB_MIN_CONNS")); err == nil && n >= 0 {
		cfg.MinConns = int32(n)
	}
	if cfg.MinConns > cfg.MaxConns {
		cfg.MinConns = cfg.MaxConns
	}
}
