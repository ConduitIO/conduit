// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package emit

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// dsnQuote output is read back by pgx, the parser the Postgres connector uses:
// every representable value must come back byte for byte, as the database
// name, and must never add a parameter of its own.
func TestDSNQuote_RoundTripsThroughPgx(t *testing.T) {
	values := []string{
		"shop", "my shop", "a'b", `a\b`, `a\`, `'`, `\'`, "a=b", "sslmode=disable", "a b=c",
		"x\ty", "x\ny", "x\ry", "x\vy", "x\fy", "shop\nhost=attacker.example",
		"shop' host='attacker.example", `shop\' host=attacker.example `, "ünï cödé", "a b", "-",
	}
	for _, v := range values {
		q, err := dsnQuote(v)
		if err != nil {
			t.Errorf("dsnQuote(%q): %v", v, err)
			continue
		}
		cfg, err := pgconn.ParseConfig("host=db.internal.example user=dbz dbname=" + q + " sslmode=require")
		if err != nil {
			t.Errorf("dsnQuote(%q) = %s: pgx refuses it: %v", v, q, err)
			continue
		}
		if cfg.Database != v {
			t.Errorf("dsnQuote(%q) = %s reads back as dbname %q", v, q, cfg.Database)
		}
		if cfg.Host != "db.internal.example" || cfg.User != "dbz" || len(cfg.RuntimeParams) != 0 || cfg.TLSConfig == nil || len(cfg.Fallbacks) != 0 {
			t.Errorf("dsnQuote(%q) = %s changed another part: %+v", v, q, cfg)
		}
	}
}

func TestDSNQuote_Forms(t *testing.T) {
	tests := []struct{ in, want string }{
		{"shop", "shop"},
		{"", "''"},
		{"my shop", "'my shop'"},
		{"a'b", `'a\'b'`},
		{`a\b`, `'a\\b'`},
		{"a=b", "'a=b'"},
		{"a\nb", "'a\nb'"},
	}
	for _, tt := range tests {
		got, err := dsnQuote(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("dsnQuote(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
}

// A value no quoting can carry fails closed: never truncated at the NUL,
// never replaced (invariant 6).
func TestDSNQuote_Unrepresentable(t *testing.T) {
	for _, v := range []string{"a\x00b", "\x00", "a\xffb"} {
		if got, err := dsnQuote(v); err == nil {
			t.Errorf("dsnQuote(%q) = %q, want an error", v, got)
		}
	}
}
