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

package cutover

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/conduitio/conduit-connector-postgres/source/dbzoffset"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/jackc/pgx/v5"
)

func pubMismatch(pub, why string) error {
	ce := conduiterr.New(kcmigrate.CodePublicationMismatch, fmt.Sprintf("publication %q %s", pub, why))
	ce.Suggestion = "Conduit's publication must list exactly the pipeline's tables, with every operation published and no row filter or column list: " +
		"drop it if nothing uses it, or choose another logrepl.publicationName, then redo the cutover. " +
		"It is never altered here: pgoutput reads the historic catalog, so a table added after a slot exists silently loses its earlier WAL."
	return ce
}

// EnsurePublication creates Conduit's publication for tables when it does not
// exist, and when it does, checks that it is exactly what the cutover would
// have created. It never alters an existing publication: a publication
// changed under an existing slot makes pgoutput skip the earlier WAL of the
// changed tables (B3), and "repair" cannot tell whether a slot of another
// pipeline uses it. The publication is created before the slot, always.
//
// It returns the publication's identity (dbzoffset.PublicationIdentity), which
// the slot's creation must not change.
func EnsurePublication(ctx context.Context, q Querier, versionNum int, name string, tables []Table) (string, error) {
	var exists bool
	if err := q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = $1)", name).Scan(&exists); err != nil {
		return "", pgErr("cannot read publications", err)
	}
	if !exists {
		quoted := make([]string, len(tables))
		for i, t := range tables {
			quoted[i] = t.Quoted()
		}
		stmt := "CREATE PUBLICATION " + pgx.Identifier{name}.Sanitize() + " FOR TABLE " + strings.Join(quoted, ", ") +
			" WITH (publish = 'insert, update, delete, truncate')"
		if _, err := q.Exec(ctx, stmt); err != nil {
			return "", pgErr(fmt.Sprintf("cannot create publication %q", name), err)
		}
	}
	if err := checkPublication(ctx, q, versionNum, name, tables); err != nil {
		return "", err
	}
	id, err := dbzoffset.PublicationIdentity(ctx, q, name)
	if err != nil {
		return "", cerrors.Errorf("publication identity: %w", err)
	}
	return id, nil
}

func checkPublication(ctx context.Context, q Querier, versionNum int, name string, tables []Table) error {
	var all, ins, upd, del, trunc bool
	if err := q.QueryRow(ctx, "SELECT puballtables, pubinsert, pubupdate, pubdelete, pubtruncate FROM pg_publication WHERE pubname = $1", name).
		Scan(&all, &ins, &upd, &del, &trunc); err != nil {
		return pgErr(fmt.Sprintf("cannot read publication %q", name), err)
	}
	switch {
	case all:
		return pubMismatch(name, "is FOR ALL TABLES, whose membership cannot be trimmed to the pipeline's tables")
	case !ins || !upd || !del || !trunc:
		return pubMismatch(name, "does not publish every operation (insert, update, delete, truncate), so changes would be missed")
	}
	if versionNum >= 150000 {
		var schemas, filtered int
		if err := q.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_publication_namespace n JOIN pg_publication p ON p.oid = n.pnpubid WHERE p.pubname = $1),
			(SELECT count(*) FROM pg_publication_rel r JOIN pg_publication p ON p.oid = r.prpubid WHERE p.pubname = $1 AND (r.prqual IS NOT NULL OR r.prattrs IS NOT NULL))`, name).
			Scan(&schemas, &filtered); err != nil {
			return pgErr(fmt.Sprintf("cannot read publication %q", name), err)
		}
		if schemas > 0 {
			return pubMismatch(name, "includes whole schemas (FOR TABLES IN SCHEMA)")
		}
		if filtered > 0 {
			return pubMismatch(name, "has a row filter or a column list, so it publishes less than the pipeline's tables")
		}
	}
	// The tables are read and compared as (schema, name): "a.b".c and
	// a."b.c" share the text a.b.c, so a string comparison would accept a
	// publication of the other table.
	rows, err := q.Query(ctx, `SELECT n.nspname, c.relname FROM pg_publication_rel r
		JOIN pg_publication p ON p.oid = r.prpubid JOIN pg_class c ON c.oid = r.prrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE p.pubname = $1`, name)
	if err != nil {
		return pgErr(fmt.Sprintf("cannot read the tables of publication %q", name), err)
	}
	defer rows.Close()
	var have []Table
	for rows.Next() {
		var t Table
		if err := rows.Scan(&t.Schema, &t.Name); err != nil {
			return pgErr("cannot read a publication table", err)
		}
		have = append(have, t)
	}
	if err := rows.Err(); err != nil {
		return pgErr("cannot read the tables of publication "+name, err)
	}
	return comparePublicationTables(name, have, tables)
}

// comparePublicationTables is checkPublication's decision on the tables of
// Conduit's publication (have) against the pipeline's (want), as relations.
func comparePublicationTables(name string, have, want []Table) error {
	have, want = slices.Clone(have), slices.Clone(want)
	slices.SortFunc(have, compareTables)
	slices.SortFunc(want, compareTables)
	// Invariant 3: Conduit's slot streams what this publication lists, so it
	// must list exactly the pipeline's tables, compared by (schema, name).
	// guard: cutover-conduit-publication-tables tests=^TestComparePublicationTables$
	if !slices.Equal(have, want) {
		return pubMismatch(name, fmt.Sprintf("lists [%s], and the pipeline's tables are [%s]", quotedList(have), quotedList(want)))
	}
	return nil
}
