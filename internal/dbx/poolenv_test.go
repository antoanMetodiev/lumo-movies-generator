package dbx

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestApplyPoolEnv(t *testing.T) {
	cases := []struct {
		max, min         string
		wantMax, wantMin int32
	}{
		{"", "", 5, 2},      // unset: Dial's values stay
		{"3", "0", 3, 0},    // the Oracle side-by-side setting
		{"10", "", 10, 2},   // only the max
		{"1", "", 1, 1},     // min is capped at max
		{"abc", "-1", 5, 2}, // invalid: ignored
		{"0", "4", 5, 4},    // max 0 is ignored, min applies
		{" 3", "x", 5, 2},   // not a clean number: ignored
	}
	for _, c := range cases {
		t.Setenv("DB_MAX_CONNS", c.max)
		t.Setenv("DB_MIN_CONNS", c.min)
		cfg, err := pgxpool.ParseConfig("postgres://u:p@localhost:5432/db")
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns, cfg.MinConns = 5, 2
		applyPoolEnv(cfg)
		if cfg.MaxConns != c.wantMax || cfg.MinConns != c.wantMin {
			t.Errorf("max=%q min=%q: got %d/%d, want %d/%d", c.max, c.min, cfg.MaxConns, cfg.MinConns, c.wantMax, c.wantMin)
		}
	}
}
